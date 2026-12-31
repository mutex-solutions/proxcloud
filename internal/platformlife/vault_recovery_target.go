package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

type vaultRecoverySeed interface {
	vaultInstallSeed
	DeleteApplicationUID(context.Context, string, string, string) error
}

type vaultRecoveryCluster interface {
	vaultInstallCluster
	ListPods(context.Context, string, string) ([]map[string]any, error)
	DeleteCRRevision(context.Context, string, string, string, string, string, string) error
	CreateVaultClaim(context.Context, kamajik8s.VaultClaimRequest) (kamajik8s.StoreClaimCreated, error)
}

// vaultRestoreTarget is what a recovery asks of the voter on the new disk,
// first empty and then with the snapshot in it.
type vaultRestoreTarget interface {
	ActiveCluster(context.Context) (string, error)
	VerifyActive(context.Context, string) error
	WithVaultRestore(context.Context, string, string, func(string) error) error
	RestoreSnapshot(context.Context, string, io.Reader, int64) error
	RotateServiceLogins(context.Context, vault.AppRole, vault.BootstrapRoles) error
	WithVaultEvidence(context.Context, string, string, func(string) error) error
	VerifyAudit(context.Context, string) error
	VerifyRecoveryControl(context.Context, string, vault.RecoveryControl) error
	vaultRaft
	CloseIdleConnections()
}

// vaultRecoveryRun takes one open case from the fenced source to a restored and
// verified Vault on new disks, under the platform-run and site locks. It never
// deletes a claim: the old disks and every earlier target stay. With three voters
// the first one gets the snapshot, and the others join it with empty disks.
type vaultRecoveryRun struct {
	v      *vaultInstall
	r      *vaultJobRecord
	seed   vaultRecoverySeed
	wl     vaultRecoveryCluster
	anchor vaultRecoveryAnchor
	dial   func(ca, cert, key []byte) (vaultRestoreTarget, error)
	backup func(VaultEvidenceMaterial) (*VaultBackup, error)
	// bucket makes the backup bucket and its two users when the object store has lost them.
	bucket func(context.Context, VaultEvidenceMaterial) error
	// reload reads the committed record on the session that owns the locks.
	reload     func(context.Context) (*vaultJobRecord, error)
	save       func(context.Context, *vaultJobRecord) error
	saveLogins func(context.Context, *Secrets) error
	spent      bool // the one restore of this case was permitted, so it may have been sent
	// What a cutover needs besides: the commit that makes the restored Vault the
	// recorded one, the access of the projects, and a snapshot of a closed site.
	rebind   func(context.Context, *Installation, *Secrets, *vaultJobRecord) error
	projects func(context.Context, *Installation, VaultCutover) ([]VaultFenceEntry, error)
	snapshot func(context.Context, *vaultJobRecord) error
}

const vaultRestoredNote = "The snapshot is on the new disk and its checks passed. Vault is still closed: continue to settle the access of each project and to open it."

func (x *vaultRecoveryRun) run(ctx context.Context) (VaultInstallProgress, error) {
	// The portal's own phase can be older than the case: its database may have
	// been put back after the restore was sent.
	if err := x.readCase(ctx); err != nil {
		return VaultInstallProgress{Phase: x.r.Recovery.Phase, CaseID: x.r.Recovery.CaseID}, err
	}
	caseID := x.r.Recovery.CaseID
	for {
		p := VaultInstallProgress{Phase: x.r.Recovery.Phase, CaseID: caseID}
		var step func(context.Context) (string, error)
		switch p.Phase {
		case vaultRecoveryFenced, vaultRecoverySourceOff, vaultRecoveryClaimed, vaultRecoveryStarting:
			if x.spent {
				return p, VaultInstallStop("The one restore of this case was used, but the portal's record is from before it. Replace the case with vault-continuity, then open the recovery again.")
			}
		}
		switch p.Phase {
		case vaultRecoveryFenced:
			step = x.stopSource
		case vaultRecoverySourceOff:
			step = x.claimTarget
		case vaultRecoveryClaimed:
			step = x.startTarget
		case vaultRecoveryStarting:
			step = x.checkTarget
		case VaultRecoveryReady:
			if x.spent {
				step = func(ctx context.Context) (string, error) { return "", x.enter(ctx, vaultRecoveryUncertain, nil) }
				break
			}
			// Seen again, so that the reason a restore would refuse has a reader.
			_, _, c, waiting, err := x.observe(ctx)
			if c != nil {
				c.CloseIdleConnections()
			}
			p.Waiting = waiting
			return p, err
		case vaultRecoveryPosting, vaultRecoveryStopped, vaultRecoveryUncertain:
			step = x.settle
		case string(VaultOwnerReview), string(VaultReplayJournal), string(VaultRebuildGrants):
			step = x.takeTarget
		case vaultRecoveryJoining:
			step = x.joinTarget
		case vaultRecoverySettling:
			step = x.settleProjects
		case VaultRecoveryBackup:
			if x.r.busy(time.Now()) {
				p.Waiting = vaultBackupInterrupted
			}
			return p, nil
		case vaultRecoveryReleasing:
			step = x.release
		case "":
			p.Phase = VaultRecoveryFinished
			return p, nil
		default:
			return p, ErrVaultPreserved
		}
		var err error
		if p.Waiting, err = step(ctx); err != nil || p.Waiting != "" {
			return p, err
		}
	}
}

func (x *vaultRecoveryRun) readCase(ctx context.Context) error {
	r := x.r
	caseID, spent, err := x.anchor.recoveryState(ctx, r.ID, r.ClusterID, r.SealID)
	released := r.Recovery.Phase == vaultRecoveryReleasing && caseID == ""
	if err != nil || caseID != r.Recovery.CaseID && !released {
		return VaultInstallStop("The independent continuity storage cannot be read, or it names another recovery case. If an operator fenced a new one there, open the recovery again.")
	}
	x.spent = spent
	return nil
}

// enter commits the next phase together with what the step reached.
func (x *vaultRecoveryRun) enter(ctx context.Context, phase string, set func(*vaultRecovery)) error {
	next := *x.r
	next.Recovery.Phase = phase
	if set != nil {
		set(&next.Recovery)
	}
	if err := x.save(ctx, &next); err != nil {
		return err
	}
	*x.r = next
	return nil
}

// target is the installation as it is when its voters run on the new disks. Only
// the checks see it; the stored workload record stays on the old disks.
func (x *vaultRecoveryRun) target() *Installation {
	in, st := *x.v.in, *x.v.in.Status.Vault
	st.Onboarding, st.Workload = x.r.Recovery.Claim, x.r.Recovery.Target
	in.Status.Vault = &st
	return &in
}

// stopSource ends the old voters for good: first Argo CD, which would make them
// again, then their StatefulSets. It is over only when no pod can write to a disk.
func (x *vaultRecoveryRun) stopSource(ctx context.Context) (string, error) {
	if err := x.v.checkNamespace(ctx); err != nil {
		return "", err
	}
	id, name, names := x.v.in.ID, applicationName(*x.v.bom.Feature(FeatureVault)), x.v.in.vaultNames()
	app, err := x.seed.GetApplication(ctx, argoNamespace, name)
	if err != nil {
		return "", ErrVaultUnavailable
	}
	if app != nil {
		if l := dig(app, "metadata", "labels"); dig(l, "app.kubernetes.io/managed-by") != ManagedBy || dig(l, "proxcloud.io/platform-installation") != id || dig(l, "proxcloud.io/component") != FeatureVault {
			return "", VaultInstallStop("Argo CD's Vault application is not the one of this installation. Nothing was changed.")
		}
		// It has no finalizer: what it made stays.
		if x.seed.DeleteApplicationUID(ctx, argoNamespace, name, str(app, "metadata", "uid")) != nil {
			return "", VaultInstallStop("Argo CD's Vault application could not be deleted. Continue again.")
		}
		if app, err = x.seed.GetApplication(ctx, argoNamespace, name); err != nil || app != nil {
			return "Waiting for Argo CD's Vault application to go.", nil
		}
	}
	// All of them are checked before the first one goes.
	revisions := map[string]string{}
	for i := range x.v.in.Spec.Vault.voters() {
		name := names.set(i)
		set, err := x.wl.GetCR(ctx, "apps", "v1", "statefulsets", FeatureVault, name)
		if err != nil {
			return "", ErrVaultUnavailable
		}
		if set == nil || dig(set, "metadata", "deletionTimestamp") != nil {
			continue
		}
		// Without this policy its claims, and with them the old disk, go too.
		if !sameJSON(dig(set, "spec", "selector", "matchLabels"), names.claim(i).Labels()) || str(set, "spec", "persistentVolumeClaimRetentionPolicy", "whenDeleted") != "Retain" {
			return "", VaultInstallStop("The StatefulSet vault/" + name + " is not the chart's, or it does not keep its claims. No voter was stopped.")
		}
		revisions[name] = str(set, "metadata", "resourceVersion")
	}
	for name, revision := range revisions {
		if x.wl.DeleteCRRevision(ctx, "apps", "v1", "statefulsets", FeatureVault, name, revision) != nil {
			return "", VaultInstallStop("The StatefulSet vault/" + name + " could not be deleted. Continue again.")
		}
	}
	for i := range x.v.in.Spec.Vault.voters() {
		if set, err := x.wl.GetCR(ctx, "apps", "v1", "statefulsets", FeatureVault, names.set(i)); err != nil {
			return "", ErrVaultUnavailable
		} else if set != nil {
			return "Waiting for Kubernetes to delete the StatefulSet vault/" + names.set(i) + " of an old voter.", nil
		}
	}
	pods, err := x.wl.ListPods(ctx, FeatureVault, "")
	if err != nil {
		return "", ErrVaultUnavailable
	}
	for _, pod := range pods {
		if len(podClaims(pod)) != 0 {
			return "Waiting for the pod vault/" + str(pod, "metadata", "name") + " to stop: it can still write to a Vault disk. If its machine is lost, make sure that the machine is off and then delete the pod by hand.", nil
		}
	}
	// The first-start file of an earlier target opens nothing any more.
	secret := names.bootstrap()
	live, err := x.wl.GetCore(ctx, "secrets", FeatureVault, secret)
	if err != nil {
		return "", ErrVaultUnavailable
	}
	if live != nil {
		if str(live, "metadata", "labels", "installation") != id || str(live, "metadata", "labels", "app.kubernetes.io/managed-by") != ManagedBy {
			return "", VaultInstallStop("The Secret vault/" + secret + " was not made by the portal.")
		}
		if x.wl.DeleteCoreUID(ctx, "secrets", FeatureVault, secret, str(live, "metadata", "uid")) != nil {
			return "", ErrVaultUnavailable
		}
	}
	return "", x.enter(ctx, vaultRecoverySourceOff, nil)
}

func podClaims(pod any) []string {
	var claims []string
	volumes, _ := dig(pod, "spec", "volumes").([]any)
	for _, v := range volumes {
		if name, _ := dig(v, "persistentVolumeClaim", "claimName").(string); name != "" {
			claims = append(claims, name)
		}
	}
	return claims
}

// claimTarget makes the claim of each voter in the next free slot. A claim has the
// case ID, so one with a lost answer is recognized. It must still be Pending and
// as it was sent: such a claim has no disk, and nothing used it. Any other claim
// is left alone and its slot passed over.
func (x *vaultRecoveryRun) claimTarget(ctx context.Context) (string, error) {
	if err := x.v.checkNamespace(ctx); err != nil {
		return "", err
	}
	w := x.v.in.Status.Vault.Workload
	class, err := x.wl.GetClusterScoped(ctx, "storage.k8s.io", "v1", "storageclasses", "std")
	classUID := str(class, "metadata", "uid")
	if err != nil || !vaultStdClass(ctx, x.wl, classUID, x.v.in.Spec.Storage.Boot) {
		return "", VaultInstallStop("The storage class std is not the one of this platform, or could not be read.")
	}
	q := x.v.in.vaultNames().claim(0)
	q.Operation, q.NamespaceUID, q.SizeGiB, q.Slot = x.r.Recovery.CaseID, w.NamespaceUID, w.SizeGiB, x.r.Recovery.Target.DataSlot
slots:
	for last := q.Slot + 32; q.Slot < last; q.Slot++ {
		claim := VaultOnboarding{Operation: q.Operation, Phase: vaultClaimPending, NamespaceUID: w.NamespaceUID, ClassUID: classUID, ClaimGiB: w.SizeGiB, Replicas: x.v.in.Status.Vault.Onboarding.Replicas}
		for i := range x.v.in.Spec.Vault.voters() {
			q.Member = i
			name := q.Name()
			live, err := x.wl.GetCore(ctx, "persistentvolumeclaims", FeatureVault, name)
			if err == nil && live == nil {
				// Whatever the answer was: only the claim read back counts.
				_, _ = x.wl.CreateVaultClaim(ctx, q)
				live, err = x.wl.GetCore(ctx, "persistentvolumeclaims", FeatureVault, name)
			}
			if err != nil || live == nil {
				return "", VaultInstallStop("The claim vault/" + name + " could not be made or read. Continue again.")
			}
			got, err := q.ConfirmPending(live)
			if err != nil {
				continue slots
			}
			if i == 0 {
				claim.ClaimUID, claim.ClaimVersion = got.UID, got.ResourceVersion
			} else {
				claim.Peers[i-1] = VaultClaimReceipt{got.UID, got.ResourceVersion}
			}
		}
		return "", x.enter(ctx, vaultRecoveryClaimed, func(rec *vaultRecovery) {
			rec.Claim, rec.Target = claim, w
			rec.Target.DataSlot, rec.Target.ClaimUID, rec.Target.VolumeUID, rec.Target.VolumeHandle = q.Slot, claim.ClaimUID, "", ""
			if x.v.in.Spec.Vault.threeVoters() {
				rec.Target.HAStage, rec.Target.Peers = vaultStageSeed, [vaultHAVoters - 1]VaultMember{}
			}
		})
	}
	return "", VaultInstallStop("The namespace vault has too many old Raft claims. Delete the ones that no restore needs any more.")
}

// logins opens what this case made for its target, and makes it the first time.
func (x *vaultRecoveryRun) logins(ctx context.Context) (vaultBootstrap, VaultEvidenceMaterial, error) {
	material, err := x.r.openMaterial(x.v.keys)
	if err != nil {
		return vaultBootstrap{}, material, ErrVaultRestore
	}
	before := x.v.sec.Vault.Bootstrap
	b, err := x.v.in.prepareRecoveryLogins(x.v.keys, x.v.sec, x.r.Recovery.CaseID, material)
	if err != nil {
		return b, material, ErrVaultRestore
	}
	// Saved before the target gets any of them, so that no crash can leave a
	// restored voter with logins that nobody knows.
	if x.v.sec.Vault.Bootstrap != before {
		err = x.saveLogins(ctx, x.v.sec)
	}
	return b, material, err
}

// startTarget applies the voter of the new slot with the same seal and
// certificates, and a first-start file that allows one restore and nothing else.
func (x *vaultRecoveryRun) startTarget(ctx context.Context) (string, error) {
	names := x.v.in.vaultNames()
	needed := []string{names.edgeTLS()}
	for i := range x.v.in.Spec.Vault.voters() {
		needed = append(needed, names.tls(i))
	}
	for _, name := range needed {
		if live, err := x.wl.GetCore(ctx, "secrets", FeatureVault, name); err != nil || live == nil {
			return "", VaultInstallStop("The Secret vault/" + name + " is gone or could not be read. The voter cannot start without it.")
		}
	}
	sealUID, err := x.v.sealSecret(ctx)
	if err != nil {
		return "", err
	}
	b, _, err := x.logins(ctx)
	if err != nil {
		return "", err
	}
	if !b.Replaces.IsZero() { // a renewal began before the case
		if waiting, err := x.v.placeCertificates(ctx, b); err != nil || waiting != "" {
			return waiting, err
		}
	}
	initialize, err := b.Restore.RestoreInit()
	if err != nil {
		return "", err
	}
	if _, err := x.v.secret(ctx, names.bootstrap(), false, map[string][]byte{"initialize.json": initialize}); err != nil {
		return "", err
	}
	v := *x.v
	v.in, v.slot = x.target(), x.r.Recovery.Target.DataSlot
	if err := v.apply(ctx, true); err != nil {
		return "", err
	}
	return "", x.enter(ctx, vaultRecoveryStarting, func(rec *vaultRecovery) { rec.Target.SealSecretUID = sealUID })
}

// checkTarget records the disk once everything that a restore needs is seen.
func (x *vaultRecoveryRun) checkTarget(ctx context.Context) (string, error) {
	b, _, err := x.logins(ctx)
	if err != nil {
		return "", err
	}
	_, t, c, waiting, err := x.observe(ctx)
	if err != nil || waiting != "" {
		return waiting, err
	}
	defer c.CloseIdleConnections()
	switch err := c.WithVaultRestore(ctx, b.Restore.RoleID, b.Restore.SecretID, func(string) error { return nil }); {
	case errors.Is(err, vault.ErrDenied), errors.Is(err, vault.ErrInvalid), errors.Is(err, vault.ErrIdentity):
		return "", VaultInstallStop("The new voter refuses the login that its first start creates, so its disk is not taken for empty. Seconds after a start this can pass: continue again.")
	case err != nil:
		return x.v.waiting(ctx, "Waiting for the new voter's first start to finish."), nil
	}
	return "", x.enter(ctx, VaultRecoveryReady, func(rec *vaultRecovery) { rec.Target = t.Status.Vault.Workload })
}

// observe looks at the live target. The proof has only what was seen now or
// what this case recorded; the installation returned has the disk filled in.
func (x *vaultRecoveryRun) observe(ctx context.Context) (p VaultRestoreProof, t *Installation, c vaultRestoreTarget, waiting string, err error) {
	wait := func(what string) (VaultRestoreProof, *Installation, vaultRestoreTarget, string, error) {
		return VaultRestoreProof{}, nil, nil, x.v.waiting(ctx, what), nil
	}
	fail := func(err error) (VaultRestoreProof, *Installation, vaultRestoreTarget, string, error) {
		return VaultRestoreProof{}, nil, nil, "", err
	}
	if err := x.v.checkNamespace(ctx); err != nil {
		return fail(err)
	}
	t = x.target()
	w, names := &t.Status.Vault.Workload, t.vaultNames()
	claim := names.claim(0).Name()
	pvc, err := x.wl.GetCore(ctx, "persistentvolumeclaims", FeatureVault, claim)
	if err != nil {
		return fail(ErrVaultUnavailable)
	}
	if str(pvc, "metadata", "uid") != w.ClaimUID {
		return fail(VaultInstallStop("The claim vault/" + claim + " is gone or was replaced: it is not the one this case made."))
	}
	if str(pvc, "status", "phase") == "Pending" {
		return wait("Waiting for the new voter's disk.")
	}
	pv, err := x.wl.GetClusterScoped(ctx, "", "v1", "persistentvolumes", "pvc-"+w.ClaimUID)
	if err != nil {
		return fail(ErrVaultUnavailable)
	}
	volume, handle, ok := t.vaultDisk(x.r.Site.Region, 0, pvc, pv)
	if !ok || w.VolumeUID != "" && (w.VolumeUID != volume || w.VolumeHandle != handle) {
		return fail(VaultInstallStop("The disk bound to the claim vault/" + claim + " is not the one the platform's storage driver makes for it."))
	}
	w.VolumeUID, w.VolumeHandle = volume, handle
	if r := t.recordedVault(); r == nil || t.verifyVaultMounts(ctx, x.wl, x.v.sec, x.v.keys, r) != nil {
		return fail(VaultInstallStop("The namespace, new disk or seal is not what this case recorded, or could not be read."))
	}
	// The policies that let in the portal alone are part of the application. The
	// objects of a workload edge are not rendered now, and are not pruned.
	app, err := x.seed.GetApplication(ctx, argoNamespace, applicationName(*x.v.bom.Feature(FeatureVault)))
	if err != nil {
		return fail(ErrVaultUnavailable)
	}
	_, _, synced := appState(app)
	p.TargetIsolated = sameJSON(dig(app, "spec", "source", "helm", "valuesObject", "dataSlot"), w.DataSlot) && (synced || onlyPruneLeft(app))
	pods, err := x.wl.ListPods(ctx, FeatureVault, "")
	if err != nil {
		return fail(ErrVaultUnavailable)
	}
	var voter map[string]any
	for _, pod := range pods {
		claims := podClaims(pod)
		if len(claims) == 0 {
			continue
		}
		if str(pod, "metadata", "name") != names.pod(0) || !slices.Equal(claims, []string{claim}) {
			return fail(VaultInstallStop("The pod vault/" + str(pod, "metadata", "name") + " uses a Vault disk that is not the new one. Nothing was restored."))
		}
		voter = pod
	}
	p.SourceFenced = voter != nil
	if !p.TargetIsolated || voter == nil || !mountsBootstrap(voter) || dig(voter, "metadata", "deletionTimestamp") != nil || condition(voter, "Ready") != "True" {
		return wait("Waiting for the empty voter on the new disk.")
	}
	m, err := x.v.portalIdentity()
	if err != nil {
		return fail(err)
	}
	defer clear(m.Key)
	if c, err = x.dial(m.CA, m.Cert, m.Key); err != nil {
		return fail(ErrVaultPreserved)
	}
	switch cluster, err := c.ActiveCluster(ctx); {
	case errors.Is(err, vault.ErrUnavailable):
		c.CloseIdleConnections()
		return wait("Waiting for the empty voter to answer on Vault's private address.")
	case err != nil, cluster == x.r.ClusterID:
		c.CloseIdleConnections()
		return fail(VaultInstallStop("What answers on Vault's private address is not an empty voter of the pinned version."))
	}
	// ActiveCluster accepts only the pinned server version.
	p.ClusterID, p.SealID, p.ServerVersion = x.r.ClusterID, x.r.SealID, vault.ServerVersion
	p.OldVolumeUID, p.TargetVolumeUID = x.v.in.Status.Vault.Workload.VolumeUID, volume
	p.RecoveryKitChecked, p.ChangesFrozen = !x.r.Recovery.KitOpenedAt.IsZero(), x.r.closed() && x.r.Recovery.CaseID != ""
	p.MaxBytes = min(vaultMaxSnapshot, int64(w.SizeGiB)*vaultGiB)
	return p, t, c, "", nil
}

// restore sends the snapshot once: a normal restore, never forced and never
// repeated. Every outcome after the posting checkpoint stays closed. begin is
// called when all that can be checked before it has passed.
func (x *vaultRecoveryRun) restore(ctx context.Context, begin func() error) (VaultRecoveryAction, error) {
	in, r := x.v.in, x.r
	if r.Recovery.Phase != VaultRecoveryReady {
		return "", ErrVaultAccessClosed
	}
	source := r.Recovery.Source
	if !r.matchesSite(in) || !r.Site.Custody.matches(r.ID, r.SealID, time.Now().UTC()) || r.Site.Challenge != nil || !source.Control.Valid() {
		return "", ErrVaultRestore
	}
	if err := x.readCase(ctx); err != nil {
		return "", err
	}
	if x.spent {
		return "", ErrVaultRestoreUncertain
	}
	caseID := r.Recovery.CaseID
	head, err := x.anchor.RecoveryHead(ctx, r.ID, r.ClusterID, r.SealID, caseID)
	if err != nil || !head.valid() || head != r.Recovery.IndependentlyFenced {
		return "", ErrVaultAccessClosed
	}
	b, material, err := x.logins(ctx)
	if err != nil {
		return "", err
	}
	backup, err := x.backup(material)
	if err != nil {
		return "", ErrVaultRestore
	}
	defer backup.closeIdleConnections()
	p, _, c, waiting, err := x.observe(ctx)
	if err != nil {
		return "", err
	}
	if waiting != "" {
		return "", VaultInstallStop(waiting)
	}
	defer c.CloseIdleConnections()
	if !backup.boundTo(r.ID, r.SealID) || !p.matches(source) {
		return "", ErrVaultRestore
	}
	if err := begin(); err != nil {
		return "", err
	}
	var action VaultRecoveryAction
	ctx, cancel := context.WithTimeout(ctx, 70*time.Minute)
	defer cancel()
	err = c.WithVaultRestore(ctx, b.Restore.RoleID, b.Restore.SecretID, func(token string) error {
		var err error
		action, err = r.restore(ctx, x.save, func() error {
			if err := backup.restoreIsolated(ctx, source, p, c, token, func(ctx context.Context) error {
				// Re-read the posting checkpoint on the session that owns the locks,
				// before and after the one independent permit is used.
				posting := func() bool {
					current, err := x.reload(ctx)
					return err == nil && current.matchesSite(in) && current.Recovery == r.Recovery
				}
				version := sha256.Sum256([]byte(source.Version))
				dispatch := vaultRestoreDispatch{TargetVolumeUID: p.TargetVolumeUID, SnapshotVersionSHA256: hex.EncodeToString(version[:]), SnapshotSHA256: source.SHA256}
				return guardVaultRestoreDispatch(ctx, posting, func() error {
					return x.anchor.consumeRecoveryDispatch(ctx, r.ID, r.ClusterID, r.SealID, caseID, head, dispatch)
				})
			}); err != nil {
				return err
			}
			return x.takeOver(ctx, c, b, material)
		}, func() VaultRecoveryAction { return x.action(ctx, backup) })
		return err
	})
	return action, err
}

// connect opens the portal's own identity for whatever voter answers now.
func (x *vaultRecoveryRun) connect() (vaultRestoreTarget, error) {
	var m vaultTLSIdentity
	defer func() { clear(m.Key) }()
	if x.v.in.openVaultCredential(x.v.keys, vaultTLSPurpose, x.v.sec.Vault.RuntimeTLS, &m) != nil {
		return nil, ErrVaultPreserved
	}
	c, err := x.dial(m.CA, m.Cert, m.Key)
	if err != nil {
		return nil, ErrVaultPreserved
	}
	return c, nil
}

// takeOver proves the snapshot in the target and makes its new logins the
// current ones. It is safe to repeat.
func (x *vaultRecoveryRun) takeOver(ctx context.Context, c vaultRestoreTarget, b vaultBootstrap, material VaultEvidenceMaterial) error {
	if verifyRestoredVault(ctx, c, b, x.r.ClusterID, x.r.Recovery.Source.Control) != nil ||
		x.v.in.useRecoveryLogins(x.v.keys, x.v.sec, b, &material) != nil || x.saveLogins(ctx, x.v.sec) != nil ||
		x.r.sealMaterial(x.v.keys, material) != nil {
		return ErrVaultRestoreUncertain
	}
	return nil
}

func (x *vaultRecoveryRun) action(ctx context.Context, backup *VaultBackup) VaultRecoveryAction {
	return x.r.recoveryAction(func(best, previous VaultJournalHead) bool {
		return backup.walkFence(ctx, x.r.ClusterID, best, previous, ignoreVaultFence) == nil
	})
}

// settle ends a restore whose outcome this portal does not know. While the
// independent permit is unused, nothing was sent and the target is still empty.
// Once it is used, only the target can say what happened: the original cluster
// answers there, or the case is spent. It never sends a snapshot.
func (x *vaultRecoveryRun) settle(ctx context.Context) (string, error) {
	if !x.spent {
		return "", x.enter(ctx, vaultRecoveryStarting, nil)
	}
	c, err := x.connect()
	if err != nil {
		return "", err
	}
	defer c.CloseIdleConnections()
	if c.VerifyActive(ctx, x.r.ClusterID) != nil {
		return "The one restore of this case was sent and its outcome is not known. Waiting for the original Vault cluster to answer on the new disk. A large snapshot takes time; if this stays, the snapshot was not taken: read the voter's log, then replace this case with vault-continuity and open the recovery again.", nil
	}
	b, material, err := x.logins(ctx)
	if err != nil {
		return "", err
	}
	backup, err := x.backup(material)
	if err != nil {
		return "", ErrVaultRestore
	}
	defer backup.closeIdleConnections()
	if x.takeOver(ctx, c, b, material) != nil {
		return "", VaultInstallStop("The original Vault cluster answers on the new disk, but its audit device, logins or test data did not pass the checks. It stays closed. Continue again, or replace this case.")
	}
	return "", x.enter(ctx, string(x.action(ctx, backup)), nil)
}
