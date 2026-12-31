package platformlife

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// VaultCutover is what the project service gets to settle the access of every
// project on the restored voter.
type VaultCutover struct {
	CaseID string
	// Proven: the portal database was not put back, and its journal is complete.
	// Only then can a project open without a review by its owner.
	Proven bool
	// Journal is the whole verified history. A deletion in it can be undone by
	// the snapshot and must be applied again.
	Journal []VaultFenceEntry
}

// vaultCaseContinuity is the independent head as the cutover of one open case
// sees it. The ordinary interface refuses everything while a case is open.
type vaultCaseContinuity struct {
	anchor vaultRecoveryAnchor
	caseID string
}

func (vaultCaseContinuity) Prepared(context.Context, string, string, string) error {
	return ErrVaultContinuity
}
func (c vaultCaseContinuity) Check(ctx context.Context, id, cluster, seal string, head VaultJournalHead) error {
	return c.anchor.checkCase(ctx, id, cluster, seal, c.caseID, head)
}
func (c vaultCaseContinuity) Advance(ctx context.Context, id, cluster, seal string, previous, next VaultJournalHead) error {
	return c.anchor.advanceCase(ctx, id, cluster, seal, c.caseID, previous, next)
}

// takeTarget restarts the restored voter without the file that let the snapshot
// in and checks that it is the original cluster on the new disk. One voter is
// then the recorded one; of three, the other two join first.
func (x *vaultRecoveryRun) takeTarget(ctx context.Context) (string, error) {
	next, st := *x.v.in, *x.v.in.Status.Vault
	st.Workload = x.r.Recovery.Target
	next.Status.Vault = &st
	if r := next.recordedVault(); r == nil || next.verifyVaultMounts(ctx, x.wl, x.v.sec, x.v.keys, r) != nil {
		return "", VaultInstallStop("The namespace, new disk or seal is not what this case recorded, or could not be read.")
	}
	v := *x.v
	v.in, v.slot = &next, st.Workload.DataSlot
	if waiting, err := v.withoutBootstrap(ctx); err != nil || waiting != "" {
		return waiting, err
	}
	if err := x.runsOn(ctx, &next); err != nil {
		return "", err
	}
	c, err := x.connect()
	if err != nil {
		return "", err
	}
	defer c.CloseIdleConnections()
	switch err := c.VerifyActive(ctx, x.r.ClusterID); {
	case errors.Is(err, vault.ErrUnavailable):
		return v.waiting(ctx, "Waiting for the restarted voter to answer on its private address."), nil
	case err != nil:
		return "", VaultInstallStop("After its restart the voter on the new disk is not the original Vault cluster. Vault stays closed. Look at the voter's log.")
	}
	if next.Spec.Vault.threeVoters() {
		action := VaultRecoveryAction(x.r.Recovery.Phase)
		return "", x.enter(ctx, vaultRecoveryJoining, func(rec *vaultRecovery) { rec.Action = action })
	}
	return "", x.record(ctx, &next)
}

// joinTarget starts the next voter on its new disk, as the first setup does. The
// case stays closed, and the old record in place, until all three are healthy.
func (x *vaultRecoveryRun) joinTarget(ctx context.Context) (string, error) {
	material, err := x.r.openMaterial(x.v.keys)
	if err != nil {
		return "", ErrVaultPreserved
	}
	c, err := x.connect()
	if err != nil {
		return "", err
	}
	defer c.CloseIdleConnections()
	v := *x.v
	v.in = x.target()
	w, waiting, err := v.joinNext(ctx, c, vault.AppRole{RoleID: material.EvidenceRoleID, SecretID: material.EvidenceSecretID})
	if err != nil || waiting != "" {
		return waiting, err
	}
	if w.HAStage != vaultStageThree {
		return "", x.enter(ctx, vaultRecoveryJoining, func(rec *vaultRecovery) { rec.Target = w })
	}
	next, st := *x.v.in, *x.v.in.Status.Vault
	st.Workload = w
	next.Status.Vault = &st
	if err := x.runsOn(ctx, &next); err != nil {
		return "", err
	}
	return "", x.record(ctx, &next)
}

// runsOn: the pod of each voter uses its recorded disk of in, and no other.
func (x *vaultRecoveryRun) runsOn(ctx context.Context, in *Installation) error {
	names := in.vaultNames()
	for i := range in.Status.Vault.Workload.members() {
		pod, err := x.wl.GetCore(ctx, "pods", FeatureVault, names.pod(i))
		if err != nil {
			return ErrVaultUnavailable
		}
		if pod == nil || mountsBootstrap(pod) || dig(pod, "metadata", "deletionTimestamp") != nil || !slices.Equal(podClaims(pod), []string{names.claim(i).Name()}) {
			return VaultInstallStop("The pod vault/" + names.pod(i) + " does not run on the claim " + names.claim(i).Name() + ".")
		}
	}
	return nil
}

// record commits the restored Vault as the workload of the installation. The
// portal's logins and the evidence material are bound to that record, so they are
// sealed again in the same commit. The old disks stay, and an Apply accepts them.
func (x *vaultRecoveryRun) record(ctx context.Context, next *Installation) error {
	sec, r, err := x.r.resealVault(x.v.keys, x.v.in, next, x.v.sec, nil)
	if err != nil {
		return err
	}
	r.RetainedDisks = append(slices.Clone(r.RetainedDisks), x.v.in.Status.Vault.Workload)
	if r.Recovery.Action == "" { // else kept since the other voters began to join
		r.Recovery.Action = VaultRecoveryAction(r.Recovery.Phase)
	}
	r.Recovery.Target, r.Recovery.Phase = next.Status.Vault.Workload, vaultRecoverySettling
	if err := x.rebind(ctx, next, &sec, &r); err != nil {
		return err
	}
	*x.v.in, *x.v.sec, *x.r = *next, sec, r
	return nil
}

// resealVault is sec and the record for next, which is in with another workload
// record: what is bound to that record is sealed again. client replaces the
// portal's certificate, nil keeps it. The caller commits all three at once.
func (r *vaultJobRecord) resealVault(keys *textcrypt.BlobKeys, in, next *Installation, old *Secrets, client *vaultKeyPair) (Secrets, vaultJobRecord, error) {
	fail := func() (Secrets, vaultJobRecord, error) { return Secrets{}, vaultJobRecord{}, ErrVaultPreserved }
	material, err := r.openMaterial(keys)
	if err != nil || old.Vault == nil {
		return fail()
	}
	var identity vaultTLSIdentity
	defer func() { clear(identity.Key) }()
	var login vaultAppRole
	sec, sealed := *old, *old.Vault
	sec.Vault = &sealed
	if in.openVaultCredential(keys, vaultTLSPurpose, sealed.RuntimeTLS, &identity) != nil ||
		in.openVaultCredential(keys, vaultLoginPurpose, sealed.Provisioner, &login) != nil {
		return fail()
	}
	if client != nil {
		clear(identity.Key)
		identity.Cert, identity.Key = client.Cert, slices.Clone(client.Key)
	}
	if sealed.RuntimeTLS, err = next.sealVaultCredential(keys, vaultTLSPurpose, identity); err != nil {
		return fail()
	}
	if sealed.Provisioner, err = next.sealVaultCredential(keys, vaultLoginPurpose, login); err != nil {
		return fail()
	}
	after, site := *r, *r.Site
	site.WorkloadDigest = vaultWorkloadDigest(next)
	after.Site = &site
	if !after.matchesSite(next) || after.sealMaterial(keys, material) != nil {
		return fail()
	}
	return sec, after, nil
}

func (s *Store) saveRestoredVault(ctx context.Context, in *Installation, sec *Secrets, r *vaultJobRecord) error {
	return s.saveResealedVault(ctx, r.RetainedDisks[len(r.RetainedDisks)-1], in, sec, r)
}

// saveResealedVault commits the result of resealVault. old is the workload
// record that it replaces. Without a sealed set in sec the stored one stays.
func (s *Store) saveResealedVault(ctx context.Context, old VaultWorkload, in *Installation, sec *Secrets, r *vaultJobRecord) error {
	now := time.Now().UTC()
	return s.DB.WithTx(ctx, func(tc context.Context) error {
		ok, err := s.installations().SetFieldsOne(tc, pgdoc.M{"_id": in.ID, "status.vault.sealId": in.Status.Vault.SealID,
			"status.vault.workload.claimUid": old.ClaimUID, "status.vault.workload.clientCertSha256": old.ClientCertSum},
			pgdoc.M{"status.vault.workload": in.Status.Vault.Workload, "updatedAt": now}, nil)
		if err != nil || !ok {
			return ErrVaultPreserved
		}
		set := pgdoc.M{"vault.runtimeTls": sec.Vault.RuntimeTLS, "vault.provisioner": sec.Vault.Provisioner, "updatedAt": now}
		if sec.Vault.Bootstrap != (vaultCredentialBlob{}) {
			set["vault.bootstrap"] = sec.Vault.Bootstrap
		}
		ok, err = s.secrets().SetByID(tc, in.ID, set, nil)
		if err != nil || !ok {
			return ErrVaultPreserved
		}
		return s.saveVaultJob(tc, r)
	})
}

// settleProjects gives every project a new access generation, records each in
// the journal, and leaves closed what is not proven. See CutoverProjects.
func (x *vaultRecoveryRun) settleProjects(ctx context.Context) (string, error) {
	r := x.r
	material, err := r.openMaterial(x.v.keys)
	if err != nil {
		return "", ErrVaultPreserved
	}
	backup, err := x.backup(material)
	if err != nil {
		return "", ErrVaultPreserved
	}
	defer backup.closeIdleConnections()
	journal, err := x.settleJournal(ctx, backup, material)
	if err != nil {
		return "", err
	}
	if x.projects == nil {
		return "", ErrVaultUnavailable
	}
	changes, err := x.projects(ctx, x.v.in, VaultCutover{CaseID: r.Recovery.CaseID, Journal: journal,
		Proven: r.Recovery.Action == VaultRebuildGrants && r.Recovery.PortalUntouched})
	switch {
	case errors.Is(err, ErrVaultBusy):
		return "Not every project is settled yet: there are many, or one still has a Vault request that must end. Continue again.", nil
	case err != nil:
		return "", VaultInstallStop("The access of the projects could not be settled: the restored voter or the portal database did not answer. Continue again.")
	}
	for _, e := range changes {
		if slices.Contains(journal, e) {
			continue
		}
		if err := x.journal(ctx, backup, e); err != nil {
			return "", VaultInstallStop("The journal did not take the cutover of a project. The backup bucket and the independent continuity storage must both answer. Continue again.")
		}
	}
	return "", x.enter(ctx, VaultRecoveryBackup, nil)
}

// settleJournal brings the portal to the independent head and returns the
// verified history. A change that was cut off before the case is completed when
// the history ends at it. Its effect needs no replay: the cutover blocks every
// login and applies each recorded deletion again.
func (x *vaultRecoveryRun) settleJournal(ctx context.Context, b *VaultBackup, material VaultEvidenceMaterial) ([]VaultFenceEntry, error) {
	const refused = errVaultJournalGone
	r := x.r
	best, err := x.anchor.RecoveryHead(ctx, r.ID, r.ClusterID, r.SealID, r.Recovery.CaseID)
	if err != nil {
		return nil, errVaultNoAnchor
	}
	if best, err = x.refillJournal(ctx, b, material, best); err != nil {
		return nil, err
	}
	if r.Pending != nil && r.endsAt(b, best) {
		if x.journal(ctx, b, *r.Pending) != nil {
			return nil, refused
		}
		best = r.Head
	}
	var entries []VaultFenceEntry
	if best.Sequence < r.Head.Sequence || b.walkFence(ctx, r.ClusterID, best, r.Head, func(_ uint64, e VaultFenceEntry) error {
		entries = append(entries, e)
		return nil
	}) != nil {
		return nil, refused
	}
	if r.Pending == nil && best == r.Head {
		return entries, nil
	}
	next := *r
	next.Head, next.Pending = best, nil
	// The portal did not know of these changes: its database was put back, also if
	// that was after the case opened and whatever was said then.
	next.Recovery.PortalUntouched = false
	if err := x.save(ctx, &next); err != nil {
		return nil, err
	}
	*r = next
	return entries, nil
}

const errVaultJournalGone = VaultInstallStop("The journal in the backup bucket cannot be read, or it does not lead to the head in the independent continuity storage. If the bucket was put back from a copy, put the missing objects of its prefix fence/ back too. If the bucket or the whole store was lost, give the portal the exported copy of this snapshot as for a restore from an exported copy: it then makes the bucket again. Then continue again.")

// refillJournal puts the journal of a lost bucket back from the exported copy that the operator has mounted, and returns
// the independent head. Entries after the copy are gone for good. An entry "lost" takes the place of each, and one more
// entry moves the independent head to the new history, which leaves every project to a review. Without a mounted copy, or
// with a whole journal, nothing changes. All is read and checked before the first write, no object is ever replaced, and
// the same call again goes on.
func (x *vaultRecoveryRun) refillJournal(ctx context.Context, b *VaultBackup, material VaultEvidenceMaterial, best VaultJournalHead) (VaultJournalHead, error) {
	r := x.r
	copied, err := b.copiedJournal(ctx, r.Recovery.Source)
	if err != nil {
		return best, VaultInstallStop("The mounted copy cannot be read, or it is not an export of the snapshot of this case. Nothing was written to the backup bucket. Mount the right copy, or remove the mount if the store still has its journal. Then continue again.")
	}
	if copied == nil {
		return best, nil
	}
	if x.bucket(ctx, material) != nil {
		return best, VaultInstallStop("The internal object store did not answer, or it did not take the backup bucket with its two users. Repair the store, then continue again.")
	}
	var head VaultJournalHead
	var missing [][]byte
	lost := false
	for n := uint64(1); n <= best.Sequence; n++ {
		raw, found, err := b.journalRead(ctx, r.ClusterID, n)
		switch {
		case err != nil || found && missing != nil: // unreadable, or a hole: not a lost bucket
			return best, errVaultJournalGone
		case !found && n <= uint64(len(copied)):
			raw = copied[n-1]
		case !found:
			if raw, _, err = b.nextFence(r.ClusterID, head, VaultFenceEntry{Action: vaultFenceLost}); err != nil {
				return best, errVaultJournalGone
			}
		}
		if !found {
			missing = append(missing, raw)
		}
		e, ok := b.fenceEntry(raw, r.ClusterID, head)
		if !ok {
			return best, errVaultJournalGone
		}
		head = nextHead(n, raw)
		known := n == r.Head.Sequence || n == r.LastGoodHead.Sequence
		switch {
		case known && (head == r.Head || head == r.LastGoodHead):
			lost = false // what an earlier case lost is part of the history that the portal knows
		case e.Action == vaultFenceLost:
			lost = true
		case known:
			return best, errVaultJournalGone
		}
	}
	if head != best && !lost {
		return best, errVaultJournalGone
	}
	first := best.Sequence - uint64(len(missing)) + 1
	for i, raw := range missing {
		if b.putFence(ctx, r.ClusterID, first+uint64(i), raw) != nil {
			return best, errVaultJournalGone
		}
	}
	if head == best {
		return best, nil
	}
	last := VaultFenceEntry{Action: vaultFenceLost}
	if r.Pending != nil { // a change that was cut off is still known
		last = *r.Pending
	}
	next, err := b.AppendFence(ctx, r.ClusterID, head, last)
	if err != nil {
		return best, errVaultJournalGone
	}
	if x.anchor.advanceCase(ctx, r.ID, r.ClusterID, r.SealID, r.Recovery.CaseID, best, next) != nil {
		return best, errVaultNoAnchor
	}
	return next, nil
}

// endsAt: head is the record's own head, or the one that its pending entry makes.
func (r *vaultJobRecord) endsAt(b *VaultBackup, head VaultJournalHead) bool {
	if head == r.Head || r.Pending == nil {
		return head == r.Head
	}
	_, next, err := b.nextFence(r.ClusterID, r.Head, *r.Pending)
	return err == nil && head == next
}

// journal is AppendFence for a cutover: the same steps in the same order, against
// the head of the open case.
func (x *vaultRecoveryRun) journal(ctx context.Context, b *VaultBackup, e VaultFenceEntry) error {
	r := x.r
	if r.Pending == nil {
		next := *r
		next.Pending = &e
		if err := x.save(ctx, &next); err != nil {
			return err
		}
		*r = next
	}
	return r.finishFence(ctx, e, func() (VaultJournalHead, error) {
		return advanceVaultFence(ctx, vaultCaseContinuity{x.anchor, r.Recovery.CaseID}, r, b, e)
	}, func() error {
		current, err := x.reload(ctx)
		if err != nil || current == nil || current.Head != r.Head || current.Pending == nil || *current.Pending != e {
			return ErrVaultAccessClosed
		}
		return nil
	}, x.save)
}

// finish backs up the restored voter, which also checks its audit device, its
// test data and its snapshot login, and then opens Vault.
func (x *vaultRecoveryRun) finish(ctx context.Context, begin func() error) error {
	if err := x.readCase(ctx); err != nil {
		return err
	}
	r := x.r
	if r.busy(time.Now()) {
		return ErrVaultBusy
	}
	if err := begin(); err != nil {
		return err
	}
	if err := x.snapshot(ctx, r); err != nil {
		return err
	}
	if !r.verifiedSnapshot() || r.LastGoodHead != r.Head || r.Failure != "" || r.Attempting {
		return ErrVaultBackup
	}
	return x.leave(ctx, r.Head)
}

// leave commits that nothing is left to check, and with which independent head
// the case ends.
func (x *vaultRecoveryRun) leave(ctx context.Context, head VaultJournalHead) error {
	if err := x.enter(ctx, vaultRecoveryReleasing, func(rec *vaultRecovery) { rec.IndependentlyFenced = head }); err != nil {
		return err
	}
	_, err := x.release(ctx)
	return err
}

// release opens the site: first in the independent storage and then, last of
// all, in the portal. Until both are done the site is closed.
func (x *vaultRecoveryRun) release(ctx context.Context) (string, error) {
	r := x.r
	if x.anchor.endRecovery(ctx, r.ID, r.ClusterID, r.SealID, r.Recovery.CaseID, r.Recovery.IndependentlyFenced) != nil {
		return "", errVaultNoAnchor
	}
	next := *r
	next.LastRecovery = &VaultRecoveryOutcome{CaseID: r.Recovery.CaseID, Snapshot: r.Recovery.Source.TakenAt, ClosedAt: r.Recovery.StartedAt, OpenedAt: time.Now().UTC(), Abandoned: r.Recovery.Action == ""}
	next.Recovery = vaultRecovery{}
	if err := x.save(ctx, &next); err != nil {
		return "", err
	}
	*r = next
	return "", nil
}

// abandon ends a case that has changed nothing yet. The old voter must answer
// from its recorded disk, and the journal must end where the independent storage
// says: then nothing is lost and no access is older than it was.
func (x *vaultRecoveryRun) abandon(ctx context.Context) (string, error) {
	r, in := x.r, x.v.in
	if err := x.readCase(ctx); err != nil {
		return "", err
	}
	if r.Recovery.Phase == vaultRecoveryReleasing {
		return x.release(ctx)
	}
	const stopped = VaultInstallStop("An old voter is stopped already or does not run on its recorded disk, so this case cannot be abandoned now. If only its machine is down, repair that and send this again. Otherwise continue the recovery.")
	if r.Recovery.Phase != vaultRecoveryFenced || x.spent {
		return "", stopped
	}
	if err := x.v.checkNamespace(ctx); err != nil {
		return "", err
	}
	for i := range in.Spec.Vault.voters() {
		set, err := x.wl.GetCR(ctx, "apps", "v1", "statefulsets", FeatureVault, in.vaultNames().set(i))
		if err != nil {
			return "", ErrVaultUnavailable
		}
		if set == nil || dig(set, "metadata", "deletionTimestamp") != nil {
			return "", stopped
		}
	}
	switch err := x.runsOn(ctx, in); {
	case errors.Is(err, ErrVaultUnavailable):
		return "", err
	case err != nil:
		return "", stopped
	}
	app, err := x.seed.GetApplication(ctx, argoNamespace, applicationName(*x.v.bom.Feature(FeatureVault)))
	if err != nil {
		return "", ErrVaultUnavailable
	}
	if app == nil { // stopSource deletes it first, and was cut off there
		x.v.slot = in.Status.Vault.Workload.DataSlot
		if err := x.v.apply(ctx, false); err != nil {
			return "", err
		}
	}
	material, err := r.openMaterial(x.v.keys)
	if err != nil {
		return "", ErrVaultPreserved
	}
	backup, err := x.backup(material)
	if err != nil {
		return "", ErrVaultPreserved
	}
	defer backup.closeIdleConnections()
	head, err := x.anchor.RecoveryHead(ctx, r.ID, r.ClusterID, r.SealID, r.Recovery.CaseID)
	if err != nil {
		return "", errVaultNoAnchor
	}
	// A pending change is left to the maintenance pass, which completes it.
	if !r.endsAt(backup, head) || r.Pending == nil && backup.WalkFence(ctx, r.ClusterID, r.Head, ignoreVaultFence) != nil {
		return "", VaultInstallStop("The portal, the backup bucket and the independent continuity storage do not have the same journal: one of them was put back. This case cannot be abandoned. Continue the recovery.")
	}
	if in.verifyVaultMounts(ctx, x.wl, x.v.sec, x.v.keys, in.recordedVault()) != nil {
		return "", VaultInstallStop("The namespace, disk or seal of the old voter is not the recorded one, or could not be read.")
	}
	c, err := x.connect()
	if err != nil {
		return "", err
	}
	defer c.CloseIdleConnections()
	if c.VerifyActive(ctx, r.ClusterID) != nil || c.WithVaultEvidence(ctx, material.EvidenceRoleID, material.EvidenceSecretID, func(token string) error {
		return c.VerifyAudit(ctx, token)
	}) != nil {
		return "", VaultInstallStop("The old voter does not answer as the recorded Vault cluster with a working audit device. Repair it and send this again, or continue the recovery.")
	}
	return "", x.leave(ctx, head)
}
