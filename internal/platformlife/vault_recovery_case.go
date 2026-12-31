package platformlife

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// VaultRecoveryRequest opens a recovery case. Snapshot is the time of one that
// VaultRecovery lists. KitAnswer is the challenge inside the recovery kit: it
// shows that someone can open the file that holds the seal key. The two flags
// are what the operator knows about the site; false means that the portal
// database or the backup store was, or may have been, put back as well.
type VaultRecoveryRequest struct {
	Revision                          int64
	Snapshot                          time.Time
	KitAnswer                         string
	PortalUntouched, JournalUntouched bool
}

// VaultRecoverySource is a snapshot that a case can restore. What was written
// after TakenAt is lost.
type VaultRecoverySource struct {
	TakenAt time.Time `json:"takenAt"`
	Bytes   int64     `json:"bytes"`
}

// VaultRecoveryView is the preview of a recovery and the state of an open one.
type VaultRecoveryView struct {
	VaultInstallProgress
	Rev       int64  `json:"rev"`
	ClusterID string `json:"clusterId"`
	// Snapshots starts with the newest. Selected is the one of the open case.
	Snapshots []VaultRecoverySource `json:"snapshots"`
	Selected  *VaultRecoverySource  `json:"selected,omitempty"`
	// ClosedAt is when the case closed Vault: the end of the loss window.
	ClosedAt time.Time `json:"closedAt,omitzero"`
	// Projects have data or a setup in this Vault. Those in Review stay closed
	// after a cutover until their owner has reviewed them.
	Projects []string `json:"projects"`
	Review   []string `json:"review"`
	// Last is the case that ended last.
	Last *VaultRecoveryOutcome `json:"last,omitempty"`
}

// VaultRecoveryOutcome is how a case ended. What was written between Snapshot
// and ClosedAt is lost, unless the case was abandoned.
type VaultRecoveryOutcome struct {
	CaseID    string    `json:"caseId"`
	Snapshot  time.Time `json:"snapshot"`
	ClosedAt  time.Time `json:"closedAt"`
	OpenedAt  time.Time `json:"openedAt"`
	Abandoned bool      `json:"abandoned"`
}

// VaultBindingReview is the phase of a project's Vault that a cutover left closed.
const VaultBindingReview = "review"

// recoverySources are the verified copies, the newest first. Each needs the test
// data that proves it after a restore.
func (r *vaultJobRecord) recoverySources() []VaultSnapshot {
	var out []VaultSnapshot
	if r.verifiedSnapshot() && r.LastGood.Control.Valid() {
		out = append(out, r.LastGood)
	}
	for _, c := range r.Captures {
		if c.Verified && c.Object != r.LastGood.Object && c.ClusterID == r.ClusterID && c.Control.Valid() && vaultManifestMatches(r.ID, r.SealID, c.VaultSnapshot, vaultMaxSnapshot) {
			out = append(out, c.VaultSnapshot)
		}
	}
	slices.SortFunc(out, func(a, b VaultSnapshot) int { return b.TakenAt.Compare(a.TakenAt) })
	return out
}

// VaultRecovery reads the record only: it says what a recovery would restore and
// whom it affects, or where an open case stands.
func (j *VaultJobs) VaultRecovery(ctx context.Context, id string) (VaultRecoveryView, error) {
	v := VaultRecoveryView{Snapshots: []VaultRecoverySource{}, Projects: []string{}, Review: []string{}}
	if j == nil || j.Store == nil || j.Store.DB == nil || !vaultInstallationID.MatchString(id) {
		return v, ErrVaultUnavailable
	}
	in, err := j.Store.Get(ctx, id)
	if err != nil {
		return v, ErrVaultUnavailable
	}
	r, err := j.Store.vaultJob(ctx, id)
	if err != nil || !r.matchesSite(in) {
		return v, VaultInstallStop("This installation has no enrolled Vault, or its record does not match the workload.")
	}
	view := func(m VaultSnapshot) VaultRecoverySource { return VaultRecoverySource{m.TakenAt, m.Size} }
	v.Rev, v.ClusterID, v.ClosedAt = in.Rev, r.ClusterID, r.Recovery.StartedAt
	v.Phase, v.CaseID, v.Waiting, v.Last = r.Recovery.Phase, r.Recovery.CaseID, recoveryHint(r.Recovery.Phase), r.LastRecovery
	if v.Phase == VaultRecoveryBackup && r.Failure != "" {
		v.Waiting = "The last try to back up the restored Vault failed: " + r.Failure + ". Remove the cause, then continue."
	}
	for _, m := range r.recoverySources() {
		v.Snapshots = append(v.Snapshots, view(m))
	}
	if r.Recovery.Source.Version != "" {
		s := view(r.Recovery.Source)
		v.Selected = &s
	}
	var rows []struct {
		Namespace struct {
			ProjectID string `json:"projectId"`
		} `json:"namespace"`
		Phase string `json:"phase"`
	}
	if err := j.Store.DB.C("vault_bindings").Find(ctx, pgdoc.M{"owner.installationId": id}, &rows); err != nil {
		return v, ErrVaultUnavailable
	}
	for _, row := range rows {
		v.Projects = append(v.Projects, row.Namespace.ProjectID)
		if row.Phase == VaultBindingReview {
			v.Review = append(v.Review, row.Namespace.ProjectID)
		}
	}
	slices.Sort(v.Projects)
	slices.Sort(v.Review)
	return v, nil
}

func recoveryHint(phase string) string {
	switch phase {
	case VaultRecoveryReady:
		return "The empty voter on the new disk passed its checks. Continue to restore the snapshot."
	case vaultRecoveryPosting:
		return "The restore runs, or its process ended. Continue to look."
	case vaultRecoveryStopped:
		return "The snapshot was not sent: it could not be read, or it is not the recorded one. Continue to try again, or replace the case to use another snapshot."
	case vaultRecoveryUncertain:
		return "The outcome of the restore is not known. Continue to ask the new voter."
	case string(VaultOwnerReview), string(VaultReplayJournal), string(VaultRebuildGrants):
		return vaultRestoredNote
	case vaultRecoveryJoining:
		return "The first voter has the snapshot. Continue to start the other two on their new disks. Vault stays closed until all three are healthy."
	case vaultRecoverySettling:
		return "The restored Vault is the recorded one. Continue to settle the access of each project."
	case VaultRecoveryBackup:
		return "Every project is settled. A snapshot of the restored Vault runs, or continue to start it."
	case vaultRecoveryReleasing:
		return "All checks passed. Continue to open Vault."
	}
	return ""
}

const vaultBackupInterrupted = "The snapshot of the restored Vault was interrupted. Its time must end before another one starts, 46 minutes after it began. Continue then."

// BeginVaultRecovery closes the region and opens a case for one snapshot. The
// close is durable in the independent storage first and then in the portal, after
// the last running request. Nothing is stopped or deleted here, and what can be
// known to prevent the restore is refused before anything closes. A case that an
// operator fenced before with vault-continuity is taken over.
func (j *VaultJobs) BeginVaultRecovery(ctx context.Context, id string, q VaultRecoveryRequest, claimCap VaultClaimCapacity) (VaultInstallProgress, error) {
	if claimCap == nil {
		return VaultInstallProgress{}, ErrVaultUnavailable
	}
	return j.beginVaultRecovery(ctx, id, q, func(ctx context.Context, in *Installation, r *vaultJobRecord, source VaultSnapshot) error {
		x, err := j.recoveryRun(ctx, in, r, claimCap)
		if err != nil {
			return err
		}
		// Later is too late: a renewal waits for the end of the case, and the case for the portal's certificate.
		identity, err := x.v.portalIdentity()
		if err != nil {
			return VaultInstallStop(err.Error() + " Send vault/certificates/renew once, then open the recovery again. Nothing was closed.")
		}
		clear(identity.Key)
		material, err := r.openMaterial(j.Store.Keys)
		if err != nil {
			return ErrVaultPreserved
		}
		backup, err := x.backup(material)
		if err != nil {
			return ErrVaultPreserved
		}
		defer backup.closeIdleConnections()
		data, err := backup.version(ctx, source)
		if err != nil {
			return VaultInstallStop("The internal object store does not give this snapshot. Nothing was closed.")
		}
		data.Close()
		return x.v.room(ctx)
	})
}

func (j *VaultJobs) beginVaultRecovery(ctx context.Context, id string, q VaultRecoveryRequest, check func(context.Context, *Installation, *vaultJobRecord, VaultSnapshot) error) (VaultInstallProgress, error) {
	var p VaultInstallProgress
	anchor, err := j.recoveryAnchor()
	if err != nil {
		return p, err
	}
	err = j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if in.Rev != q.Revision {
			return VaultInstallStop("The installation has changed: read it again and use its current rev.")
		}
		if !r.matchesSite(in) || r.Site.Challenge != nil || !r.Site.Custody.matches(id, r.SealID, time.Now().UTC()) {
			return VaultInstallStop("This installation has no enrolled Vault with a confirmed recovery kit, or its record does not match the workload.")
		}
		if r.busy(time.Now()) {
			return VaultInstallStop("A snapshot was interrupted a short time ago. Try again when its time is over.")
		}
		if !r.Site.Custody.opened(q.KitAnswer) {
			return VaultInstallStop("kitChallenge is not the challenge inside the confirmed recovery kit. Open the kit with its private key and send that value.")
		}
		i := slices.IndexFunc(r.recoverySources(), func(m VaultSnapshot) bool { return m.TakenAt.Equal(q.Snapshot) })
		if i < 0 {
			return VaultInstallStop("There is no verified snapshot of that time. Read the recovery for the ones that can be restored.")
		}
		source := r.recoverySources()[i]
		caseID, spent, err := anchor.recoveryState(ctx, id, r.ClusterID, r.SealID)
		switch {
		case err != nil:
			return errVaultNoAnchor
		case r.Recovery.Phase == vaultRecoveryReleasing && (caseID == "" || caseID == r.Recovery.CaseID):
			return VaultInstallStop("The open recovery case has only its last step left. Continue it first.")
		case r.Recovery.Phase != "" && caseID == r.Recovery.CaseID:
			if r.Recovery.Source != source {
				return VaultInstallStop("A recovery case with another snapshot is open. Continue it, or replace it with vault-continuity first.")
			}
			p = VaultInstallProgress{Phase: r.Recovery.Phase, CaseID: caseID, Waiting: recoveryHint(r.Recovery.Phase)}
			return nil
		case r.Recovery.Phase != "" && caseID == "":
			return VaultInstallStop("The independent continuity storage does not know the open recovery case. Look at that storage before anything else.")
		case spent:
			return VaultInstallStop("The recovery case " + caseID + " has used its one restore, or is from an older version. Replace it with vault-continuity first.")
		}
		if err := check(ctx, in, r, source); err != nil {
			return err
		}
		if caseID == "" {
			caseID = uuid.NewString()
		}
		head, err := anchor.FenceRecovery(ctx, id, r.ClusterID, r.SealID, caseID)
		if err != nil || !head.valid() {
			return errVaultNoAnchor
		}
		next := *r
		next.openCase(in, caseID, head, source, q, time.Now().UTC())
		if err := j.Store.saveVaultJob(ctx, &next); err != nil {
			return err
		}
		p = VaultInstallProgress{Phase: vaultRecoveryFenced, CaseID: caseID}
		return nil
	})
	if errors.Is(err, ErrVaultBusy) {
		err = VaultInstallStop("Another operation on the platform runs now. Nothing was closed: try again when it is over.")
	}
	return p, err
}

func (r *vaultJobRecord) openCase(in *Installation, caseID string, head VaultJournalHead, source VaultSnapshot, q VaultRecoveryRequest, now time.Time) {
	old := r.Recovery
	if old.Target.ClaimUID != "" && old.Target.ClaimUID != in.Status.Vault.Workload.ClaimUID {
		r.RetainedDisks = append(slices.Clone(r.RetainedDisks), old.disks())
	}
	r.Recovery = vaultRecovery{Phase: vaultRecoveryFenced, CaseID: caseID, IndependentlyFenced: head, StartedAt: now, Source: source, KitOpenedAt: now,
		PortalUntouched: q.PortalUntouched, JournalUntouched: q.JournalUntouched,
		// Never a disk that an earlier restore was meant for.
		Target: VaultWorkload{DataSlot: max(in.Status.Vault.Workload.DataSlot, old.Target.DataSlot) + 1}}
	if !old.StartedAt.IsZero() {
		r.Recovery.StartedAt = old.StartedAt // closed since then
	}
}

// disks are the target with every claim that the case made: a claim can have a disk before its voter is recorded.
func (c vaultRecovery) disks() VaultWorkload {
	w := c.Target
	if c.Claim.voters() == vaultHAVoters {
		w.HAStage = vaultStageThree
		for i := range w.Peers {
			if w.Peers[i].ClaimUID == "" {
				w.Peers[i].ClaimUID = c.Claim.Peers[i].ClaimUID
			}
		}
	}
	return w
}

const errVaultNoAnchor = VaultInstallStop("The independent continuity storage is not open in this portal, or it does not know this Vault. A recovery needs it.")

func (j *VaultJobs) recoveryAnchor() (vaultRecoveryAnchor, error) {
	if j == nil || j.Store == nil || !j.Enabled {
		return nil, ErrVaultUnavailable
	}
	anchor, ok := j.anchor().(vaultRecoveryAnchor)
	if !ok {
		return nil, errVaultNoAnchor
	}
	return anchor, nil
}

// ContinueVaultRecovery takes the open case as far as it can go now, up to an
// empty voter on a new disk (VaultRecoveryReady), and after the restore up to
// the snapshot of the restored voter (VaultRecoveryBackup). RestoreVault does
// those two. It does not wait for a machine: the same call again looks further.
func (j *VaultJobs) ContinueVaultRecovery(ctx context.Context, id, caseID string) (VaultInstallProgress, error) {
	p := VaultInstallProgress{CaseID: caseID}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err := j.withRecoveryCase(ctx, id, caseID, func(ctx context.Context, x *vaultRecoveryRun) (err error) {
		p, err = x.run(ctx)
		return err
	})
	if errors.Is(err, ErrVaultBusy) {
		// Most often its own restore: a reason to ask again, not a failure.
		if r, e := j.Store.vaultJob(ctx, id); e == nil && r != nil && r.Recovery.CaseID == caseID {
			p.Phase, p.Waiting, err = r.Recovery.Phase, "The restore or the backup of this case, or another operation on the platform, runs now. Ask again later.", nil
		}
	}
	return j.recoveryEnd(ctx, id, caseID, p, err)
}

// recoveryEnd: a call for a case that is over says so instead of a refusal.
func (j *VaultJobs) recoveryEnd(ctx context.Context, id, caseID string, p VaultInstallProgress, err error) (VaultInstallProgress, error) {
	if err != nil {
		if r, e := j.Store.vaultJob(ctx, id); e == nil && r != nil && r.Recovery.Phase == "" && r.LastRecovery != nil && r.LastRecovery.CaseID == caseID {
			return VaultInstallProgress{Phase: VaultRecoveryFinished, CaseID: caseID}, nil
		}
	}
	return p, err
}

// AbandonVaultRecovery ends a case without a restore while the old voter still
// runs on its disk: Vault opens again with all its data. The caller has the
// operator's word that neither the portal database nor the backup bucket was put
// back since Vault last served.
func (j *VaultJobs) AbandonVaultRecovery(ctx context.Context, id, caseID string) (VaultInstallProgress, error) {
	p := VaultInstallProgress{CaseID: caseID}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err := j.withRecoveryCase(ctx, id, caseID, func(ctx context.Context, x *vaultRecoveryRun) (err error) {
		p.Phase = x.r.Recovery.Phase
		if p.Waiting, err = x.abandon(ctx); err == nil && p.Waiting == "" {
			p.Phase = VaultRecoveryFinished
		}
		return err
	})
	return j.recoveryEnd(ctx, id, caseID, p, err)
}

// RestoreVault does the two long parts of a case: it sends the snapshot when the
// target is ready, and backs up the restored voter when the projects are
// settled, which also opens Vault. The caller gives it a context that outlives the
// request. begin is called under the locks right before the attempt; it is not
// called, and ErrVaultBusy returned, when there is nothing to do for this call.
func (j *VaultJobs) RestoreVault(ctx context.Context, id, caseID string, begin func() error) (VaultRecoveryAction, error) {
	var action VaultRecoveryAction
	err := j.withRecoveryCase(ctx, id, caseID, func(ctx context.Context, x *vaultRecoveryRun) (err error) {
		switch x.r.Recovery.Phase {
		case VaultRecoveryReady:
			action, err = x.restore(ctx, begin)
		case VaultRecoveryBackup:
			action, err = VaultRecoveryFinished, x.finish(ctx, begin)
		default:
			err = ErrVaultBusy
		}
		return err
	})
	return action, err
}

func (j *VaultJobs) withRecoveryCase(ctx context.Context, id, caseID string, use func(context.Context, *vaultRecoveryRun) error) error {
	anchor, err := j.recoveryAnchor()
	if err != nil {
		return err
	}
	return j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if !r.matchesSite(in) || r.Recovery.Phase == "" || r.Recovery.CaseID != caseID {
			return VaultInstallStop("This installation has no open recovery case with this ID.")
		}
		x, err := j.recoveryRun(ctx, in, r, nil)
		if err != nil {
			return err
		}
		x.anchor = anchor
		return use(ctx, x)
	})
}

func (j *VaultJobs) recoveryRun(ctx context.Context, in *Installation, r *vaultJobRecord, claimCap VaultClaimCapacity) (*vaultRecoveryRun, error) {
	s := j.Store
	if in.Status.BOM == nil {
		return nil, ErrVaultUnavailable
	}
	b, ok := Lookup(in.Status.BOM.SHA256)
	if !ok || b.Release != in.Status.BOM.Release || b.Feature(FeatureVault) == nil || b.validateVaultComponent(*b.Feature(FeatureVault)) != nil {
		return nil, VaultInstallStop("This portal does not have the platform release of the installation with its Vault chart.")
	}
	sec, err := s.Secrets(ctx, in.ID)
	if err != nil || sec == nil || sec.ID != in.ID || sec.Vault == nil {
		return nil, ErrVaultUnavailable
	}
	es, err := externalservice.NewRepo(s.DB).FindByID(ctx, in.ServiceID)
	if err != nil || es == nil || !es.IsProxmox() {
		return nil, ErrVaultUnavailable
	}
	seed, wl := RollClients(ctx, in, sec)
	if seed == nil || wl == nil {
		return nil, VaultInstallStop("The platform cluster could not be reached.")
	}
	return &vaultRecoveryRun{
		v: &vaultInstall{in: in, sec: sec, es: es, bom: b.BOM.For(in.Spec), keys: s.Keys, seed: seed, wl: wl, operation: r.Recovery.CaseID,
			room: func(ctx context.Context) error {
				err := vaultDiskPreflight(ctx, in, seed, wl, claimCap, sec.CAPI)
				if err != nil && !errors.Is(err, ErrVaultSpace) {
					return VaultInstallStop("The system machines of the platform cluster are not ready, not where the settings have them, or could not be read. The new disk needs one of them.")
				}
				return err
			}},
		r:    r,
		seed: seed, wl: wl,
		dial: func(ca, cert, key []byte) (vaultRestoreTarget, error) {
			return in.newRenderVault(false).PrivateClient(ca, cert, key)
		},
		backup: func(m VaultEvidenceMaterial) (*VaultBackup, error) { return in.VaultBackupStore(m.Writer, m.Reader) },
		bucket: func(ctx context.Context, m VaultEvidenceMaterial) error {
			var root S3Key
			if sec.StoreRoots != nil && sec.StoreRoots.Internal != nil {
				root = *sec.StoreRoots.Internal
			}
			b, err := in.PrepareVaultBackupStore(ctx, root, m.Writer, m.Reader)
			if err == nil {
				b.closeIdleConnections()
			}
			return err
		},
		reload:     func(ctx context.Context) (*vaultJobRecord, error) { return s.vaultJob(ctx, in.ID) },
		save:       s.saveVaultJob,
		saveLogins: s.saveRecoveryLogins,
		rebind:     s.saveRestoredVault,
		projects:   j.CutoverProjects,
		snapshot:   func(ctx context.Context, r *vaultJobRecord) error { return j.takeSnapshot(ctx, in, r, true) },
	}, nil
}
