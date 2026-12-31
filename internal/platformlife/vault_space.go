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
// machine. The room for its disk is checked by vaultDiskPreflight.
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
// Three voters need such a machine on each of three hosts.
func raftMemberProblem(v *VaultSpec, nodes, pods []map[string]any) string {
	needCPU, needMemory := int64(vaultMemberMilliCPU+vaultEdgeMilliCPU), int64(vaultMemberMiB+vaultEdgeMiB+v.Native.memoryMiB())<<20
	if v.Native != nil {
		needCPU += vaultEdgeMilliCPU
	}
	var left []string
	hosts := map[string]bool{}
	for _, n := range nodes {
		cpu, memory, ok := systemRoom(n, pods)
		if !ok {
			continue
		}
		if cpu >= needCPU && memory >= needMemory {
			if hosts[str(n, "metadata", "labels", storeZoneKey)] = true; len(hosts) == v.voters() {
				return ""
			}
			continue
		}
		left = append(left, fmt.Sprintf("%s has %dm and %d MiB", str(n, "metadata", "name"), max(cpu, 0), max(memory, 0)>>20))
	}
	if v.threeVoters() {
		problem := fmt.Sprintf("Each of the three voters with an edge requests %dm of CPU and %d MiB of memory on a system machine of its own Proxmox host. Hosts with such a machine that is Ready and takes pods: %d.", needCPU, needMemory>>20, len(hosts))
		if len(left) != 0 {
			problem += " Too little is left on the others: " + strings.Join(left, ", ") + "."
		}
		return problem
	}
	if len(left) == 0 {
		return "No system machine of the platform cluster is Ready and takes pods."
	}
	return fmt.Sprintf("The voter and its edge request %dm of CPU and %d MiB of memory on one system machine, and %s left. Add a system machine or give them more.", needCPU, needMemory>>20, strings.Join(left, ", "))
}

func observeVaultStore(ctx context.Context, in *Installation, wl vaultSpaceCluster) (VaultSpace, error) {
	s, v := in.Spec.ObjectStore, in.Spec.Vault
	if !in.Spec.Vault.enabled() || !s.enabled() || s.distributed() || !in.Status.StoreBootstrapDone || !in.Installed() ||
		s.InternalCapacityGiB < 1 || s.InternalCapacityGiB > 65536 || v.SnapshotBudgetGiB < 1 || v.SnapshotBudgetGiB > s.InternalCapacityGiB {
		return VaultSpace{}, ErrVaultSpace
	}
	bom, ok := Lookup(in.Status.BOM.SHA256)
	if !ok {
		return VaultSpace{}, ErrVaultSpace
	}
	route, err := bom.For(in.Spec).storeGateway()
	if err != nil {
		return VaultSpace{}, ErrVaultSpace
	}
	identity := vaultMountIdentity{namespace: route.Internal, claim: objectStoreInternal + "-data", sizeGiB: s.InternalCapacityGiB}
	for _, vol := range in.Status.Volumes {
		if vol.Component != objectStoreInternal {
			continue
		}
		if identity.handle != "" || vol.PVC != identity.namespace+"/"+identity.claim || vol.Handle == "" {
			return VaultSpace{}, ErrVaultSpace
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
		return VaultSpace{}, ErrVaultSpace
	}
	return r, nil
}

func observeVaultGrowth(ctx context.Context, in *Installation, wl vaultSpaceCluster, snapshotSize int64) bool {
	if in.recordedVault() == nil || snapshotSize < 1 || snapshotSize > vaultMaxSnapshot {
		return false
	}
	store, err := observeVaultStore(ctx, in, wl)
	if err != nil || !store.fits(0, max(snapshotSize, int64(vaultPartBytes))) {
		return false
	}
	return raftDisksHaveRoom(ctx, in, wl)
}

// raftDisksHaveRoom: every Raft disk that can be read has room, and those are a
// quorum. Three voters still take writes while one of them is down.
func raftDisksHaveRoom(ctx context.Context, in *Installation, wl vaultSpaceCluster) bool {
	w := in.Status.Vault.Workload
	names, members, measured := in.vaultNames(), w.members(), 0
	capacity := int64(w.SizeGiB) * vaultGiB
	for i, m := range members {
		// The kubelet of a machine that is down does not answer, and reads wait for this.
		one, cancel := context.WithTimeout(ctx, 5*time.Second)
		use, err := observeVaultMount(one, wl, vaultMountIdentity{namespace: FeatureVault, claim: names.claim(i).Name(), handle: m.VolumeHandle,
			claimUID: m.ClaimUID, pvUID: m.VolumeUID, sizeGiB: w.SizeGiB})
		cancel()
		if err != nil {
			continue
		}
		if use.Free < capacity/100*15+vaultGiB || use.Free > capacity || use.Used < 0 || use.Used > capacity-use.Free {
			return false
		}
		measured++
	}
	return measured > len(members)/2
}

func observeVaultMount(ctx context.Context, wl vaultSpaceCluster, identity vaultMountIdentity) (kamajik8s.ClaimUse, error) {
	var empty kamajik8s.ClaimUse
	if wl == nil || identity.handle == "" || identity.claim == "" || identity.namespace == "" || identity.sizeGiB < 1 {
		return empty, ErrVaultSpace
	}
	claim, err := wl.GetCore(ctx, "persistentvolumeclaims", identity.namespace, identity.claim)
	uid, name := str(claim, "metadata", "uid"), str(claim, "spec", "volumeName")
	if err != nil || claim["kind"] != "PersistentVolumeClaim" || str(claim, "metadata", "namespace") != identity.namespace ||
		str(claim, "metadata", "name") != identity.claim || !vaultClusterID.MatchString(uid) || identity.claimUID != "" && uid != identity.claimUID ||
		name != "pvc-"+uid || dig(claim, "metadata", "deletionTimestamp") != nil || str(claim, "status", "phase") != "Bound" {
		return empty, ErrVaultSpace
	}
	pv, err := wl.GetClusterScoped(ctx, "", "v1", "persistentvolumes", name)
	if err != nil || pv["kind"] != "PersistentVolume" || str(pv, "metadata", "name") != name || !vaultClusterID.MatchString(str(pv, "metadata", "uid")) ||
		identity.pvUID != "" && str(pv, "metadata", "uid") != identity.pvUID || dig(pv, "metadata", "deletionTimestamp") != nil || str(pv, "status", "phase") != "Bound" ||
		str(pv, "spec", "claimRef", "uid") != uid || str(pv, "spec", "claimRef", "name") != identity.claim ||
		str(pv, "spec", "claimRef", "namespace") != identity.namespace || str(pv, "spec", "csi", "driver") != csiDriver ||
		str(pv, "spec", "csi", "volumeHandle") != identity.handle || !storeQuantity(str(pv, "spec", "capacity", "storage"), identity.sizeGiB) {
		return empty, ErrVaultSpace
	}
	pods, err := wl.ListPods(ctx, identity.namespace, "")
	if err != nil || len(pods) > 32 {
		return empty, ErrVaultSpace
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
				return empty, ErrVaultSpace
			}
			node = n
		}
	}
	if node == "" {
		return empty, ErrVaultSpace
	}
	stats, err := wl.NodeClaims(ctx, node)
	if err != nil {
		return empty, ErrVaultSpace
	}
	return selectedVaultClaim(stats, identity, time.Now().UTC())
}

func selectedVaultClaim(stats []kamajik8s.ClaimUse, identity vaultMountIdentity, now time.Time) (kamajik8s.ClaimUse, error) {
	var found kamajik8s.ClaimUse
	for _, claim := range stats {
		if claim.Namespace != identity.namespace || claim.Claim != identity.claim {
			continue
		}
		if !found.At.IsZero() || claim.At.IsZero() || claim.At.After(now) || now.Sub(claim.At) > 2*time.Minute || claim.Used < 0 || claim.Free <= 0 {
			return kamajik8s.ClaimUse{}, ErrVaultSpace
		}
		found = claim
	}
	if found.At.IsZero() {
		return kamajik8s.ClaimUse{}, ErrVaultSpace
	}
	return found, nil
}
