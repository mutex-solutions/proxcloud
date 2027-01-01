package platformlife

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

const (
	vaultGiB = 1 << 30
	// Separate from the 15% floor. Fixed minimum plus a site-scaled margin;
	// this is a reserve, not a physical reservation against another writer.
	vaultWALMinimum = 4 * vaultGiB
	// The kubelet measures a volume again after one to two minutes, and a pod
	// that has just started a minute later. One missed measurement is no reason
	// to refuse data: the floors above are far larger than what fits in between.
	vaultStatsAge = 5 * time.Minute
	// The time of a measurement is from the clock of the node, not from ours.
	vaultStatsSkew = time.Minute
)

type vaultSpaceCluster interface {
	GetCore(context.Context, string, string, string) (map[string]any, error)
	GetClusterScoped(context.Context, string, string, string, string) (map[string]any, error)
	ListPods(context.Context, string, string) ([]map[string]any, error)
	NodeClaims(context.Context, string) ([]kamajik8s.ClaimUse, error)
}

type vaultMountIdentity struct {
	namespace, claim, handle string
	claimUID, pvUID          string
	sizeGiB                  int
}

// CheckVaultOnboardingSpace is a read-only gate for the trusted installer
// before it allocates Vault storage. wl is derived from the installation,
// not from HTTP input. The initial snapshot has no observed size, so use the
// Raft disk limit for the minimum retention calculation.
func (j *VaultJobs) CheckVaultOnboardingSpace(ctx context.Context, in *Installation, wl *kamajik8s.Client) error {
	if j == nil || !j.Enabled || in == nil || wl == nil || !in.Spec.Vault.enabled() || in.Spec.Vault.SizeGiB < 16 || in.Spec.Vault.SizeGiB > 4096 {
		return ErrVaultSpace
	}
	room, err := observeVaultStore(ctx, in, wl)
	if err != nil {
		return ErrVaultSpace
	}
	if _, err := room.RetentionDays(min(vaultMaxSnapshot, int64(in.Spec.Vault.SizeGiB)*vaultGiB)); err != nil {
		return err
	}
	return checkRaftRoom(ctx, in, wl)
}

// checkRaftRoom reads live whether each voter with an edge fits a system
// machine. Only an onboarding asks, before its voter starts: no restart, reshape
// or restore of a Vault that runs is refused for it. The room for its disk is checked by vaultDiskPreflight.
func checkRaftRoom(ctx context.Context, in *Installation, wl *kamajik8s.Client) error {
	nodes, err := wl.ListNodes(ctx)
	if err != nil {
		return ErrVaultSpace
	}
	pods, err := wl.ListPodsAllNamespaces(ctx, "")
	if err != nil {
		return ErrVaultSpace
	}
	if problem := raftMemberProblem(in.Spec.Vault, nodes, pods); problem != "" {
		return VaultInstallStop(problem)
	}
	return nil
}

// systemRoom is the CPU, in thousandths, and the memory that the pods on n leave,
// counted by their requests as the scheduler does. Only a system machine that is
// Ready and takes pods has room.
func systemRoom(n map[string]any, pods []map[string]any) (cpu, memory int64, ok bool) {
	cpu, okCPU := sandbox.ParseCPUMilli(dig(n, "status", "allocatable", "cpu"))
	memory, okMemory := sandbox.ParseMemBytes(dig(n, "status", "allocatable", "memory"))
	if !okCPU || !okMemory || !freshSystemNode([]map[string]any{n}) {
		return 0, 0, false
	}
	for _, p := range pods {
		if phase := str(p, "status", "phase"); str(p, "spec", "nodeName") == str(n, "metadata", "name") && phase != "Succeeded" && phase != "Failed" {
			c, m := sandbox.PodRequests(p)
			cpu, memory = cpu-c, memory-m
		}
	}
	return cpu, memory, true
}

// raftMemberProblem says why no system machine takes the voter with its edge.
// Three voters need such a machine on each of three hosts. Beside them one system
// machine must keep the room that the platform's updates need (updateMilliCPU):
// one with a voter, or one that no voter needs.
func raftMemberProblem(v *VaultSpec, nodes, pods []map[string]any) string {
	needCPU, needMemory := int64(vaultMemberMilliCPU+vaultEdgeMilliCPU), int64(vaultMemberMiB+vaultEdgeMiB+v.Native.memoryMiB())<<20
	if v.Native != nil {
		needCPU += vaultEdgeMilliCPU
	}
	var left, full []string // machines without room for a voter, and with room for a voter alone
	hosts, fit, kept := map[string]bool{}, 0, false
	for _, n := range nodes {
		cpu, memory, ok := systemRoom(n, pods)
		if !ok {
			continue
		}
		alsoCPU, alsoMemory := int64(updateMilliCPU), int64(updateMiB)<<20
		if cpu >= needCPU && memory >= needMemory {
			hosts[str(n, "metadata", "labels", storeZoneKey)] = true
			fit++
			alsoCPU, alsoMemory = alsoCPU+needCPU, alsoMemory+needMemory
			full = append(full, roomLeft(n, cpu, memory, alsoCPU, alsoMemory>>20))
		} else {
			left = append(left, roomLeft(n, cpu, memory, needCPU, needMemory>>20))
		}
		kept = kept || cpu >= alsoCPU && memory >= alsoMemory
	}
	enough := len(hosts) >= v.voters()
	updates := fmt.Sprintf("%dm of CPU and %d MiB of memory must also stay free on one system machine: an update of the platform starts a new pod there before it stops the old one.", updateMilliCPU, updateMiB)
	switch {
	case enough && (kept || fit > v.voters()):
		return ""
	case enough:
		return fmt.Sprintf("A voter and its edge fit, %dm of CPU and %d MiB of memory on one system machine. But %s Too little is left for both: %s. Add a system machine or give them more.", needCPU, needMemory>>20, updates, strings.Join(full, ", "))
	case v.threeVoters():
		problem := fmt.Sprintf("Each of the three voters with an edge requests %dm of CPU and %d MiB of memory on a system machine of its own Proxmox host. Hosts with such a machine that is Ready and takes pods: %d.", needCPU, needMemory>>20, len(hosts))
		if len(left) != 0 {
			problem += " Too little is left on the others: " + strings.Join(left, ", ") + "."
		}
		return problem + " " + updates
	case len(left) == 0:
		return "No system machine of the platform cluster is Ready and takes pods."
	}
	return fmt.Sprintf("The voter and its edge request %dm of CPU and %d MiB of memory on one system machine, and too little is left: %s. %s Add a system machine or give them more.", needCPU, needMemory>>20, strings.Join(left, ", "), updates)
}

func observeVaultStore(ctx context.Context, in *Installation, wl vaultSpaceCluster) (VaultSpace, error) {
	s, v := in.Spec.ObjectStore, in.Spec.Vault
	if !in.Spec.Vault.enabled() || !s.enabled() || s.distributed() || !in.Status.StoreBootstrapDone || !in.Installed() ||
		s.InternalCapacityGiB < 1 || s.InternalCapacityGiB > 65536 || v.SnapshotBudgetGiB < 1 || v.SnapshotBudgetGiB > s.InternalCapacityGiB {
		return VaultSpace{}, refuseSpace("the settings have no single internal store that is installed and holds the snapshot budget")
	}
	bom, ok := Lookup(in.Status.BOM.SHA256)
	if !ok {
		return VaultSpace{}, refuseSpace("this portal does not know the installed release")
	}
	route, err := bom.For(in.Spec).storeGateway()
	if err != nil {
		return VaultSpace{}, refuseSpace("the installed release has no gateway of the internal store")
	}
	identity := vaultMountIdentity{namespace: route.Internal, claim: objectStoreInternal + "-data", sizeGiB: s.InternalCapacityGiB}
	for _, vol := range in.Status.Volumes {
		if vol.Component != objectStoreInternal {
			continue
		}
		if identity.handle != "" || vol.PVC != identity.namespace+"/"+identity.claim || vol.Handle == "" {
			return VaultSpace{}, refuseSpace("the record has no single volume of the internal store")
		}
		identity.handle = vol.Handle
	}
	physical, err := observeVaultMount(ctx, wl, identity)
	if err != nil {
		return VaultSpace{}, err
	}
	return reserveVaultStore(physical, int64(identity.sizeGiB)*vaultGiB, int64(v.SnapshotBudgetGiB)*vaultGiB)
}

func reserveVaultStore(use kamajik8s.ClaimUse, capacity, budget int64) (VaultSpace, error) {
	// Charge the entire physical filesystem to the snapshot budget. This
	// upper bound includes other DB backups, all versions and orphan parts;
	// estimation by the latest version would undercount. It can decline
	// captures early. Uploads also subtract their own in-flight part bytes.
	r := VaultSpace{Capacity: capacity, Free: use.Free, Used: use.Used, Budget: budget, WALReserve: max(int64(vaultWALMinimum), capacity/10)}
	if capacity <= 0 || use.Free <= 0 || use.Free > capacity || use.Used < 0 || use.Used > capacity-use.Free || !r.fits(0, 1) {
		return VaultSpace{}, r.refuse()
	}
	return r, nil
}

func (s VaultSpace) refuse() error {
	return refuseSpace("the internal store has %s free and %s used of %s; 15%% and %s must stay free, and the snapshot budget is %s",
		vaultSize(s.Free), vaultSize(s.Used), vaultSize(s.Capacity), vaultSize(s.WALReserve), vaultSize(s.Budget))
}

// observeVaultGrowth is nil when the store and the Raft disks have room now.
func observeVaultGrowth(ctx context.Context, in *Installation, wl vaultSpaceCluster, snapshotSize int64) *VaultGate {
	name, err := vaultGateStoreRoom, error(nil)
	if in.recordedVault() == nil || snapshotSize < 1 || snapshotSize > vaultMaxSnapshot {
		err = refuseSpace("the record of the Vault or of its last snapshot is not complete")
	} else if store, e := observeVaultStore(ctx, in, wl); e != nil {
		err = e
	} else if !store.fits(0, max(snapshotSize, int64(vaultPartBytes))) {
		err = store.refuse()
	} else {
		name, err = vaultGateRaftRoom, raftDisksHaveRoom(ctx, in, wl)
	}
	if err == nil {
		return nil
	}
	return &VaultGate{name, err.Error(), time.Now().UTC()}
}

// raftDisksHaveRoom: every Raft disk that can be read has room, and those are a
// quorum. Three voters still take writes while one of them is down.
func raftDisksHaveRoom(ctx context.Context, in *Installation, wl vaultSpaceCluster) error {
	w := in.Status.Vault.Workload
	names, members, measured := in.vaultNames(), w.members(), 0
	var unread error
	capacity := int64(w.SizeGiB) * vaultGiB
	for i, m := range members {
		// The kubelet of a machine that is down does not answer, and reads wait for this.
		one, cancel := context.WithTimeout(ctx, 5*time.Second)
		use, err := observeVaultMount(one, wl, vaultMountIdentity{namespace: FeatureVault, claim: names.claim(i).Name(), handle: m.VolumeHandle,
			claimUID: m.ClaimUID, pvUID: m.VolumeUID, sizeGiB: w.SizeGiB})
		cancel()
		if err != nil {
			unread = err
			continue
		}
		if use.Free < capacity/100*15+vaultGiB || use.Free > capacity || use.Used < 0 || use.Used > capacity-use.Free {
			return refuseSpace("the Raft disk %s has %s free and %s used of %s; %s must stay free",
				names.claim(i).Name(), vaultSize(use.Free), vaultSize(use.Used), vaultSize(capacity), vaultSize(capacity/100*15+vaultGiB))
		}
		measured++
	}
	if measured > len(members)/2 {
		return nil
	}
	return refuseSpace("%d of %d Raft disks could be measured: %v", measured, len(members), unread)
}

func observeVaultMount(ctx context.Context, wl vaultSpaceCluster, identity vaultMountIdentity) (kamajik8s.ClaimUse, error) {
	var empty kamajik8s.ClaimUse
	name := identity.namespace + "/" + identity.claim
	if wl == nil || identity.handle == "" || identity.claim == "" || identity.namespace == "" || identity.sizeGiB < 1 {
		return empty, refuseSpace("the disk of claim %s is not recorded", name)
	}
	claim, err := wl.GetCore(ctx, "persistentvolumeclaims", identity.namespace, identity.claim)
	uid, volume := str(claim, "metadata", "uid"), str(claim, "spec", "volumeName")
	if err != nil || claim["kind"] != "PersistentVolumeClaim" || str(claim, "metadata", "namespace") != identity.namespace ||
		str(claim, "metadata", "name") != identity.claim || !vaultClusterID.MatchString(uid) || identity.claimUID != "" && uid != identity.claimUID ||
		volume != "pvc-"+uid || dig(claim, "metadata", "deletionTimestamp") != nil || str(claim, "status", "phase") != "Bound" {
		return empty, refuseSpace("claim %s could not be read, is not bound or is not the recorded one", name)
	}
	pv, err := wl.GetClusterScoped(ctx, "", "v1", "persistentvolumes", volume)
	if err != nil || pv["kind"] != "PersistentVolume" || str(pv, "metadata", "name") != volume || !vaultClusterID.MatchString(str(pv, "metadata", "uid")) ||
		identity.pvUID != "" && str(pv, "metadata", "uid") != identity.pvUID || dig(pv, "metadata", "deletionTimestamp") != nil || str(pv, "status", "phase") != "Bound" ||
		str(pv, "spec", "claimRef", "uid") != uid || str(pv, "spec", "claimRef", "name") != identity.claim ||
		str(pv, "spec", "claimRef", "namespace") != identity.namespace || str(pv, "spec", "csi", "driver") != csiDriver ||
		str(pv, "spec", "csi", "volumeHandle") != identity.handle || !storeQuantity(str(pv, "spec", "capacity", "storage"), identity.sizeGiB) {
		return empty, refuseSpace("the volume of claim %s could not be read or is not the recorded disk", name)
	}
	pods, err := wl.ListPods(ctx, identity.namespace, "")
	if err != nil || len(pods) > 32 {
		return empty, refuseSpace("the pods of claim %s could not be read: %d listed", name, len(pods))
	}
	node := ""
	for _, pod := range pods {
		volumes, _ := dig(pod, "spec", "volumes").([]any)
		for _, volume := range volumes {
			v, _ := volume.(map[string]any)
			if str(v, "persistentVolumeClaim", "claimName") != identity.claim {
				continue
			}
			n := str(pod, "spec", "nodeName")
			if node != "" || n == "" || len(n) > 253 || !label.MatchString(strings.ToLower(n)) ||
				str(pod, "metadata", "namespace") != identity.namespace || str(pod, "status", "phase") != "Running" || dig(pod, "metadata", "deletionTimestamp") != nil {
				return empty, refuseSpace("claim %s is not in use by exactly one running pod", name)
			}
			node = n
		}
	}
	if node == "" {
		return empty, refuseSpace("no running pod uses claim %s", name)
	}
	stats, err := wl.NodeClaims(ctx, node)
	if err != nil {
		return empty, refuseSpace("the kubelet of %s did not give the use of claim %s: %.200s", node, name, err.Error())
	}
	return selectedVaultClaim(stats, identity, time.Now().UTC())
}

func selectedVaultClaim(stats []kamajik8s.ClaimUse, identity vaultMountIdentity, now time.Time) (kamajik8s.ClaimUse, error) {
	var found kamajik8s.ClaimUse
	name := identity.namespace + "/" + identity.claim
	for _, claim := range stats {
		if claim.Namespace != identity.namespace || claim.Claim != identity.claim {
			continue
		}
		if age := now.Sub(claim.At); !found.At.IsZero() || claim.At.IsZero() || age < -vaultStatsSkew || age > vaultStatsAge || claim.Used < 0 || claim.Free <= 0 {
			return kamajik8s.ClaimUse{}, refuseSpace("the kubelet measured claim %s at %s, when the clock of the portal says %s: %d bytes free, %d used",
				name, claim.At.UTC().Format(time.RFC3339), now.Format(time.RFC3339), claim.Free, claim.Used)
		}
		found = claim
	}
	if found.At.IsZero() {
		return kamajik8s.ClaimUse{}, refuseSpace("the kubelet has no measurement of claim %s", name)
	}
	return found, nil
}
