package platformlife

import (
	"slices"
	"strconv"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

const (
	vaultHAVoters   = 3
	vaultStageSeed  = "seed"
	vaultStageJoin  = "join-one"
	vaultStageThree = "complete"
)

// Each stage of a three-voter installation has one voter more.
var vaultStages = []string{vaultStageSeed, vaultStageJoin, vaultStageThree}

// VaultMember is the disk of one voter. The handle names the Proxmox host. The
// Kubernetes node is not recorded: a machine that is replaced on the same host
// changes it.
type VaultMember struct {
	ClaimUID     string `json:"claimUid"`
	VolumeUID    string `json:"volumeUid"`
	VolumeHandle string `json:"volumeHandle"`
}

// VaultClaimReceipt is the answer to the create of one pending claim.
type VaultClaimReceipt struct {
	ClaimUID     string `json:"claimUid"`
	ClaimVersion string `json:"claimVersion"`
}

// claim is the receipt of voter i.
func (o VaultOnboarding) claim(i int) VaultClaimReceipt {
	if i == 0 {
		return VaultClaimReceipt{o.ClaimUID, o.ClaimVersion}
	}
	return o.Peers[i-1]
}

func (o VaultOnboarding) voters() int { return max(o.Replicas, 1) }

// members are the voters that the recorded stage has, in the order of their ordinals.
func (w VaultWorkload) members() []VaultMember {
	peers := max(slices.Index(vaultStages, w.HAStage), 0)
	return append([]VaultMember{{w.ClaimUID, w.VolumeUID, w.VolumeHandle}}, w.Peers[:peers]...)
}

func (v *VaultSpec) threeVoters() bool { return v != nil && v.Replicas == vaultHAVoters }

func (v *VaultSpec) voters() int {
	if v.threeVoters() {
		return vaultHAVoters
	}
	return 1
}

// vaultTopologyKept: the settings still ask for the number of voters that this
// onboarding began with. Nothing turns one voter into three, or three into one.
func (in *Installation) vaultTopologyKept() bool {
	began := in.Status.Vault.Onboarding.Replicas
	switch in.Spec.Vault.Replicas {
	case 0, 1:
		return began == 0
	case vaultHAVoters:
		return began == vaultHAVoters
	}
	return false
}

// completeVault is recordedVault once every voter of the topology is recorded.
// Logins, evidence and the provider are bound to that full set.
func (in *Installation) completeVault() *RenderVault {
	r := in.recordedVault()
	if r != nil && r.Replicas == vaultHAVoters && r.HAStage != vaultStageThree {
		return nil
	}
	return r
}

// vaultNames are the names that the chart gives to the objects of an
// installation. Three voters have other names than one, so that neither can
// take over the objects of the other. TestVaultNamesMatchChart compares them.
type vaultNames struct {
	id   string
	ha   bool
	slot int // of the disks
}

// vaultNames has the slot of the recorded disks, 0 before there are any.
func (in *Installation) vaultNames() vaultNames {
	n := vaultNames{id: in.ID, ha: in.Spec.Vault.threeVoters()}
	if in.Status.Vault != nil {
		n.slot = in.Status.Vault.Workload.DataSlot
	}
	return n
}

func (n vaultNames) ending() string {
	if n.ha {
		return "-ha"
	}
	return ""
}

// service governs the voters and starts the names of what they share.
func (n vaultNames) service() string { return "bao-" + n.id + n.ending() }

func (n vaultNames) set(i int) string {
	if i == 0 {
		return "bao-" + n.id
	}
	return "bao-" + n.id + "-peer-" + strconv.Itoa(i)
}

// pod is also the node ID of the voter in Raft.
func (n vaultNames) pod(i int) string { return n.set(i) + "-" + strconv.Itoa(i) }

func (n vaultNames) host(i int) string      { return n.pod(i) + "." + n.service() + ".vault.svc" }
func (n vaultNames) tls(i int) string       { return n.set(i) + n.ending() + "-tls" }
func (n vaultNames) edgeTLS() string        { return n.service() + "-edge-tls" }
func (n vaultNames) bootstrap() string      { return n.service() + "-bootstrap" }
func (n vaultNames) seal(key string) string { return n.service() + "-seal-" + key }

func (n vaultNames) claim(i int) kamajik8s.VaultClaimRequest {
	return kamajik8s.VaultClaimRequest{InstallationID: n.id, HA: n.ha, Member: i, Slot: n.slot}
}

// vaultPeers is what a snapshot records of its cluster: the voter that was
// active and, with three voters, the names of all of them.
type vaultPeers struct {
	Voter  string
	Voters [vaultHAVoters]string
}

func (n vaultNames) haPods() (pods [vaultHAVoters]string) {
	for i := range pods {
		pods[i] = n.pod(i)
	}
	return pods
}

// peers reads the members of a three-voter cluster from its Raft
// configuration. A voter that is down stays in there.
func (n vaultNames) peers(servers []vault.RaftServer) (vaultPeers, bool) {
	p := vaultPeers{Voters: n.haPods()}
	seen := map[string]bool{}
	for _, s := range servers {
		if !s.Voter || seen[s.NodeID] || !slices.Contains(p.Voters[:], s.NodeID) || s.Leader && p.Voter != "" {
			return vaultPeers{}, false
		}
		if seen[s.NodeID] = true; s.Leader {
			p.Voter = s.NodeID
		}
	}
	return p, len(seen) == vaultHAVoters && p.Voter != ""
}

// votersMatch: a one-voter snapshot names only its voter.
func (m VaultSnapshot) votersMatch(id string) bool {
	if m.Voters == ([vaultHAVoters]string{}) {
		return m.Voter == vaultNames{id: id}.pod(0)
	}
	return m.Voters == vaultNames{id: id, ha: true}.haPods() && slices.Contains(m.Voters[:], m.Voter)
}

// vaultDiskHost splits a volume handle into its region and Proxmox host.
func vaultDiskHost(handle string) (region, host string) {
	region, rest, _ := strings.Cut(handle, "/")
	host, _, _ = strings.Cut(rest, "/")
	return region, host
}
