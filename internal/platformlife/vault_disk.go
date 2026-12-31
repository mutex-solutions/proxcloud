package platformlife

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const (
	vaultClaimIntent  = "creating_raft_claim"
	vaultClaimPending = "raft_claim_pending"
)

// A pending PVC is not a disk birth certificate. No following transition
// mounts this claim or writes a Workload identity from a Kubernetes GET.
type vaultClaimCluster interface {
	vaultWorkloadReader
	ReadVolumeInventory(context.Context, [2]string) (*kamajik8s.VolumeInventory, error)
	ListPods(context.Context, string, string) ([]map[string]any, error)
	CreateVaultClaim(context.Context, kamajik8s.VaultClaimRequest) (kamajik8s.StoreClaimCreated, error)
}

func vaultUUIDs(ids ...string) bool {
	seen := map[string]bool{}
	for _, id := range ids {
		u, err := uuid.Parse(id)
		if err != nil || u == uuid.Nil || u.String() != id || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func vaultClaimNamespace(ctx context.Context, wl vaultClaimCluster, id string, o VaultOnboarding) bool {
	n, err := wl.GetNamespace(ctx, FeatureVault)
	return err == nil && n["apiVersion"] == "v1" && n["kind"] == "Namespace" && str(n, "metadata", "name") == FeatureVault && str(n, "metadata", "uid") == o.NamespaceUID &&
		str(n, "metadata", "labels", "installation") == id && str(n, "metadata", "labels", "app.kubernetes.io/managed-by") == ManagedBy && str(n, "metadata", "labels", "proxcloud.io/vault-operation") == o.Operation && dig(n, "metadata", "deletionTimestamp") == nil && str(n, "status", "phase") == "Active"
}

// Under the installation lock, only the namespace receipt can start this
// create. Errors after its intent leave an uncertain operation, never a retry.
// claimCap refuses the create before its intent while the candidate boot
// stores cannot hold the claim; it is given the already loaded stored CAPI
// credential, and a nil reader or credential refuses without any read.
func prepareVaultClaim(ctx context.Context, in *Installation, wl vaultClaimCluster, claimCap VaultClaimCapacity, capi *TokenCredential, save func(VaultOnboarding, VaultOnboarding) error) (VaultOnboarding, error) {
	fail := func() (VaultOnboarding, error) { return VaultOnboarding{}, ErrVaultPreserved }
	if in == nil || in.Status.Vault == nil || wl == nil || claimCap == nil || capi == nil || save == nil || !in.Spec.Vault.enabled() || !vaultInstallationID.MatchString(in.ID) || !vaultSealID.MatchString(in.Status.Vault.SealID) {
		return fail()
	}
	v, o := in.Spec.Vault, in.Status.Vault.Onboarding
	if o != (VaultOnboarding{Operation: o.Operation, NamespaceUID: o.NamespaceUID, Phase: vaultNamespaceReady}) || !vaultUUIDs(o.Operation, o.NamespaceUID) || v.Replicas != 0 && v.Replicas != 1 || v.SizeGiB < 16 || v.SizeGiB > 4096 || !vaultClaimNamespace(ctx, wl, in.ID, o) {
		return fail()
	}
	inv, err := wl.ReadVolumeInventory(ctx, [2]string{FeatureVault, "kube-system"})
	if err != nil || inv == nil || inv.PVs == nil || inv.Claims == nil {
		return fail()
	}
	classID := str(inv.Class, "metadata", "uid")
	p := pendingStorePair{ClassUID: classID}
	if !vaultUUIDs(o.Operation, o.NamespaceUID, classID) || !p.matchesClass(inv.Class, in.Spec.Storage.Boot) {
		return fail()
	}
	classOK := func() bool {
		class, err := wl.GetClusterScoped(ctx, "storage.k8s.io", "v1", "storageclasses", "std")
		return err == nil && p.matchesClass(class, in.Spec.Storage.Boot) && reflect.DeepEqual(class["parameters"], map[string]any{"storage": in.Spec.Storage.Boot, "csi.storage.k8s.io/fstype": "ext4"})
	}
	if !classOK() {
		return fail()
	}
	for _, claim := range inv.Claims {
		if str(claim, "metadata", "namespace") == FeatureVault {
			return fail()
		}
	}
	for _, pv := range inv.PVs {
		ns := str(pv, "spec", "claimRef", "namespace")
		if ns == "" || ns == FeatureVault || str(pv, "spec", "claimRef", "uid") == "" || str(pv, "status", "phase") != "Bound" || dig(pv, "metadata", "deletionTimestamp") != nil {
			return fail()
		}
	}
	pods, err := wl.ListPods(ctx, FeatureVault, "")
	if err != nil || len(pods) != 0 {
		return fail()
	}
	// Read-only headroom of the original placement, checked once and last
	// before the intent: a refusal here leaves the receipt untouched, while
	// the intent below is not retryable by discovery.
	if claimCap.CheckVaultClaimCapacity(ctx, in, capi) != nil {
		return fail()
	}
	intent := o
	intent.ClassUID, intent.ClaimGiB, intent.Phase = classID, v.SizeGiB, vaultClaimIntent
	if err := save(o, intent); err != nil {
		return fail()
	}
	if !vaultClaimNamespace(ctx, wl, in.ID, intent) || !classOK() {
		return fail()
	}
	r := kamajik8s.VaultClaimRequest{InstallationID: in.ID, Operation: o.Operation, NamespaceUID: o.NamespaceUID, SizeGiB: v.SizeGiB}
	ack, err := wl.CreateVaultClaim(ctx, r)
	if err != nil || !vaultUUIDs(o.Operation, o.NamespaceUID, classID, ack.UID) || !storeVersion(ack.ResourceVersion) {
		return fail()
	}
	got, err := wl.GetCore(ctx, "persistentvolumeclaims", FeatureVault, "raft-bao-"+in.ID+"-0")
	checked, e := r.ConfirmPending(got)
	if err != nil || e != nil || checked != ack || !vaultClaimNamespace(ctx, wl, in.ID, intent) {
		return fail()
	}
	if !classOK() {
		return fail()
	}
	next := intent
	next.Phase, next.ClaimUID, next.ClaimVersion = vaultClaimPending, ack.UID, ack.ResourceVersion
	if err := save(intent, next); err != nil {
		return fail()
	}
	return next, nil
}

// VaultClaimSelection echoes only the namespace receipt, never a claim or disk
// receipt. The installation and the live namespace are both checked under lock.
type VaultClaimSelection struct {
	Revision                int64
	Operation, NamespaceUID string
}

func (q VaultClaimSelection) Valid() bool {
	return q.Revision > 0 && vaultUUIDs(q.Operation, q.NamespaceUID)
}

func (q VaultClaimSelection) matches(id string, in *Installation) bool {
	return q.Valid() && in != nil && in.ID == id && in.Rev == q.Revision && in.Status.Vault != nil &&
		in.Status.Vault.Onboarding == (VaultOnboarding{Operation: q.Operation, NamespaceUID: q.NamespaceUID, Phase: vaultNamespaceReady})
}

// PrepareVaultRaftClaim is a separate, explicit operation, never called by
// Apply, chart rendering or generic retries. It does not bind a disk. The
// stock std class waits for a consumer; no consumer or seal is sent here.
// claimCap is the read-only capacity gate of the original placement, wired
// over the installation's own stored CAPI token; it refuses while any
// candidate system node's boot store cannot hold the claim with the headroom
// kept free, or while that cannot be read. It proves candidate free space
// only, never the actual placement, a reservation or ownership.
func (s *Store) PrepareVaultRaftClaim(ctx context.Context, id string, q VaultClaimSelection, space VaultOnboardingSpace, claimCap VaultClaimCapacity, success func(context.Context) error) (VaultOnboarding, error) {
	if s == nil || s.DB == nil || s.Keys == nil || s.enc == nil || !s.enc.HasKey() || !vaultInstallationID.MatchString(id) || !q.Valid() || space == nil || claimCap == nil || success == nil {
		return VaultOnboarding{}, ErrVaultUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var result VaultOnboarding
	err := s.DB.WithTryAdvisoryLock(ctx, "platform-run:"+id, func(lc context.Context) error {
		in, err := s.Get(lc, id)
		if err != nil || !q.matches(id, in) || in.ProvisionedBy != ByPortal || !in.Installed() || in.Status.TargetBOM != nil || in.Status.Phase != PhaseReady || in.Status.Vault.Workload != (VaultWorkload{}) || in.Status.Vault.Native != (VaultNativeRecord{}) || in.Status.Providers == nil || in.Status.Providers.ObjectStorage == "" || in.Status.Providers.Vault != "" || !in.Status.StoreBootstrapDone || !in.Spec.ObjectStore.enabled() || in.Validate() != nil || slices.ContainsFunc(in.Status.Volumes, vaultVolume) || slices.ContainsFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault }) {
			return ErrVaultPreserved
		}
		if run, err := s.ActiveRun(lc, id); err != nil || run != nil {
			return ErrRunActive
		}
		if jobs, err := s.vaultJob(lc, id); err != nil || jobs != nil {
			return ErrVaultPreserved
		}
		b, ok := Lookup(in.Status.BOM.SHA256)
		if !ok || b.Release != in.Status.BOM.Release {
			return ErrVaultUnavailable
		}
		c := b.Feature(FeatureVault)
		if c == nil || b.validateVaultComponent(*c) != nil {
			return ErrVaultUnavailable
		}
		sec, err := s.Secrets(lc, id)
		if err != nil || sec == nil || sec.ID != id || sec.Vault.withKey(s.Keys, id, in.Status.Vault.SealID, func([]byte) error { return nil }) != nil {
			return ErrVaultPreserved
		}
		seed, wl := RollClients(lc, in, sec)
		if seed == nil || wl == nil {
			return ErrVaultUnavailable
		}
		app, err := seed.GetApplication(lc, argoNamespace, applicationName(*c))
		if err != nil || app != nil {
			return ErrVaultPreserved
		}
		nodes, err := wl.ListNodes(lc)
		if err != nil || !freshSystemNode(nodes) || space.CheckVaultOnboardingSpace(lc, in, wl) != nil {
			return ErrVaultSpace
		}
		result, err = prepareVaultClaim(lc, in, wl, claimCap, sec.CAPI, func(old, next VaultOnboarding) error {
			return s.DB.WithTx(lc, func(tc context.Context) error {
				if next.Phase == vaultClaimPending {
					if err := success(tc); err != nil {
						return err
					}
				}
				return checkpointOnboarding(tc, s, id, in.Status.Vault.SealID, old, next)
			})
		})
		return err
	})
	if err != nil || result.Phase != vaultClaimPending {
		return VaultOnboarding{}, ErrVaultPreserved
	}
	return result, nil
}
