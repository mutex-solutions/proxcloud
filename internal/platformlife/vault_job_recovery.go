package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// InitializeJournal requires an independently proven fresh installation and
// an authenticated runtime observation of the cluster ID. A missing portal
// row or bucket key is not evidence of freshness, especially after rollback.
// Never synthesize a new genesis for an existing cluster.
func (j *VaultJobs) InitializeJournal(ctx context.Context, id, cluster string, fresh bool, b *VaultBackup) error {
	if j == nil || !j.Enabled || !fresh || !vaultClusterID.MatchString(cluster) {
		return ErrVaultJobsState
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if !b.boundTo(id, in.Status.Vault.SealID) {
			return ErrVaultJobsState
		}
		e := VaultFenceEntry{Action: "genesis"}
		if r == nil {
			r = &vaultJobRecord{ID: id, ClusterID: cluster, SealID: in.Status.Vault.SealID, Pending: &e}
			if _, err := j.Store.vaultJobs().InsertOne(ctx, r); err != nil {
				return ErrVaultJobsState
			}
		}
		if r.ClusterID != cluster || r.Recovery.Phase != "" {
			return ErrVaultAccessClosed
		}
		if r.Pending == nil && r.Head.valid() {
			// A repeated init does not create or alter history. Recheck its
			// head, including the absence of any unacknowledged suffix.
			return b.WalkFence(ctx, cluster, r.Head, ignoreVaultFence)
		}
		if r.Head != (VaultJournalHead{}) || r.Pending == nil || *r.Pending != e {
			return ErrVaultAccessClosed
		}
		return j.finishFence(ctx, r, b, e, func() error { return nil })
	})
}

func ignoreVaultFence(uint64, VaultFenceEntry) error { return nil }

// AppendFence persists an intent before any external change. The callback is
// the trusted lifecycle's idempotent grant/deletion mutation; it must not
// recurse into VaultJobs. A lost callback result can only be retried with the
// identical entry and an operation that verifies/uses that same item identity.
// The portal remains closed while an intent has an uncertain outcome.
func (j *VaultJobs) AppendFence(ctx context.Context, id string, b *VaultBackup, e VaultFenceEntry, apply func(context.Context) error) error {
	if j == nil || e.Action == "genesis" || !e.valid() || apply == nil {
		return ErrVaultJournal
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, _ *Installation, r *vaultJobRecord) error {
		if r == nil || !b.boundTo(id, r.SealID) || !r.Head.valid() || r.Recovery.Phase != "" || r.Site != nil && j.anchor() == nil {
			return ErrVaultAccessClosed
		}
		if r.busy(time.Now()) {
			return ErrVaultBusy
		}
		if r.Pending == nil {
			r.Pending = &e
			if err := j.Store.saveVaultJob(ctx, r); err != nil {
				return err
			}
		} else if *r.Pending != e {
			return ErrVaultAccessClosed
		}
		return j.finishFence(ctx, r, b, e, func() error {
			return apply(pgdoc.WithoutAdvisoryLockSession(ctx))
		})
	})
}

func (j *VaultJobs) advanceFence(ctx context.Context, r *vaultJobRecord, b *VaultBackup, e VaultFenceEntry) (VaultJournalHead, error) {
	_, head, err := b.nextFence(r.ClusterID, r.Head, e)
	if err != nil {
		return VaultJournalHead{}, ErrVaultJournal
	}
	// A stale intent must never occupy a sequence of the authoritative history.
	// Append only from the exact independent head. If the anchor already moved to
	// this record, the bucket must still hold it and is only read. Genesis has no
	// anchored head yet and just one possible record.
	written := false
	if r.Site != nil && r.Head.valid() {
		if j.anchor() == nil {
			return VaultJournalHead{}, ErrVaultJournal
		}
		written = j.anchor().Check(ctx, r.ID, r.ClusterID, r.SealID, head) == nil
		if !written && j.anchor().Check(ctx, r.ID, r.ClusterID, r.SealID, r.Head) != nil {
			return VaultJournalHead{}, ErrVaultJournal
		}
	}
	if !written {
		if _, err := b.AppendFence(ctx, r.ClusterID, r.Head, e); err != nil {
			return VaultJournalHead{}, ErrVaultJournal
		}
	}
	if b.walkFence(ctx, r.ClusterID, head, r.Head, ignoreVaultFence) != nil {
		return VaultJournalHead{}, ErrVaultJournal
	}
	// Stage and verify the bucket record, then advance independent
	// authority before any live mutation. An uncertain CAS leaves the
	// protected intent closed; never rewind the anchor on retry.
	if r.Site != nil && (j.anchor() == nil || j.anchor().Advance(ctx, r.ID, r.ClusterID, r.SealID, r.Head, head) != nil ||
		j.anchor().Check(ctx, r.ID, r.ClusterID, r.SealID, head) != nil) {
		return VaultJournalHead{}, ErrVaultJournal
	}
	return head, nil
}

func (j *VaultJobs) finishFence(ctx context.Context, r *vaultJobRecord, b *VaultBackup, e VaultFenceEntry, apply func() error) error {
	return r.finishFence(ctx, e, func() (VaultJournalHead, error) {
		return j.advanceFence(ctx, r, b, e)
	}, func() error {
		// The read remains on the advisory lock's database session. Never
		// start a grant change if it died during journal I/O.
		current, err := j.Store.vaultJob(ctx, r.ID)
		if err != nil || current == nil || current.Head != r.Head || current.Pending == nil || *current.Pending != e {
			return ErrVaultAccessClosed
		}
		return apply()
	}, j.Store.saveVaultJob)
}

func (r *vaultJobRecord) finishFence(ctx context.Context, e VaultFenceEntry, appendAndVerify func() (VaultJournalHead, error), apply func() error,
	save func(context.Context, *vaultJobRecord) error) error {
	if r.Pending == nil || *r.Pending != e {
		return ErrVaultAccessClosed
	}
	head, err := appendAndVerify()
	if err != nil || !head.valid() || head.Sequence != r.Head.Sequence+1 {
		return ErrVaultJournal
	}
	if ctx.Err() != nil || apply() != nil {
		return ErrVaultAccessClosed
	}
	next := *r
	next.Head, next.Pending = head, nil
	if err := save(ctx, &next); err != nil {
		return err
	}
	*r = next
	return nil
}

// Export streams the last verified snapshot, still sealed, with the journal. It
// uses the protected receipt, head and store reader, not caller-selected ones,
// and does not need the voter. Nothing is written to dst before the intent is
// audited. The receipt and the success audit are one commit after a complete
// body, on the same lock-owning session. The caller authorizes the operator.
func (j *VaultJobs) Export(ctx context.Context, id string, dst io.Writer, audit VaultAudit) (VaultExportReceipt, error) {
	return j.export(ctx, id, dst, audit, (*Installation).VaultBackupStore)
}

func (j *VaultJobs) export(ctx context.Context, id string, dst io.Writer, audit VaultAudit, open func(in *Installation, writer, reader S3Key) (*VaultBackup, error)) (VaultExportReceipt, error) {
	var receipt VaultExportReceipt
	if j == nil || dst == nil || audit == nil {
		return receipt, ErrVaultExport
	}
	err := j.Store.withVaultJob(ctx, id, vaultTransfer, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if !r.matchesSite(in) || r.closed() {
			return ErrVaultAccessClosed
		}
		if !r.verifiedSnapshot() {
			return VaultInstallStop("There is no verified snapshot to export yet.")
		}
		if r.busy(time.Now()) {
			return ErrVaultBusy
		}
		m, err := r.openMaterial(j.Store.Keys)
		if err != nil {
			return ErrVaultExport
		}
		b, err := open(in, m.Writer, m.Reader)
		if err != nil {
			return ErrVaultExport
		}
		defer b.closeIdleConnections()
		if audit(ctx, id, "export_intent") != nil {
			return ErrVaultExport
		}
		x, err := b.export(ctx, r.LastGood, r.Head, r.LastGoodHead, vaultMaxSnapshot, dst)
		if err != nil {
			return ErrVaultExport
		}
		r.LastExport = x
		if j.Store.DB.WithTx(ctx, func(tc context.Context) error {
			if err := j.Store.saveVaultJob(tc, r); err != nil {
				return err
			}
			return audit(tc, id, "export_outcome")
		}) != nil {
			return ErrVaultExport
		}
		receipt = x
		return nil
	})
	return receipt, err
}

// VaultRecoveryEvidence comes from the independently verified portal and
// journal recovery histories, not operator-supplied sequence numbers. A journal
// ahead of the portal needs a separate, trusted head (e.g. independently
// preserved evidence), not a head discovered by listing the mutable bucket.
type VaultRecoveryEvidence struct {
	CaseID                            string
	PortalUntouched, JournalUntouched bool
	JournalHead                       VaultJournalHead
}

const (
	vaultRecoveryFenced    = "recovery_fenced"
	vaultRecoveryPosting   = "restore_posting"
	vaultRecoveryStopped   = "restore_stopped"
	vaultRecoveryUncertain = "restore_uncertain"
)

type vaultRecoveryAnchor interface {
	RecoveryHead(ctx context.Context, id, cluster, seal, caseID string) (VaultJournalHead, error)
}

type vaultRecoveryDispatchAnchor interface {
	vaultRecoveryAnchor
	consumeRecoveryDispatch(ctx context.Context, id, cluster, seal, caseID string, head VaultJournalHead, dispatch vaultRestoreDispatch) error
}

// The independent record identifies what might already have been dispatched.
// It stores no body, endpoint or authentication material.
type vaultRestoreDispatch struct {
	TargetVolumeUID       string
	SnapshotVersionSHA256 string
	SnapshotSHA256        string
}

func (d vaultRestoreDispatch) valid() bool {
	return vaultClusterID.MatchString(d.TargetVolumeUID) && sha256Hex.MatchString(d.SnapshotVersionSHA256) && sha256Hex.MatchString(d.SnapshotSHA256)
}

// BeginVaultRecovery records an already independently fenced case in the
// portal. An operator must isolate ingress and stop jobs before restoring
// anything; this operation is not an assertion that any copy was untouched.
// The independent fence remains if subsequent portal writes are rolled back.
func (j *VaultJobs) BeginVaultRecovery(ctx context.Context, id, caseID string) error {
	if j == nil || !vaultClusterID.MatchString(caseID) {
		return ErrVaultRestore
	}
	anchor, ok := j.anchor().(vaultRecoveryAnchor)
	if !ok {
		return ErrVaultAccessClosed
	}
	return j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if !r.matchesSite(in) || r.busy(time.Now()) {
			return ErrVaultAccessClosed
		}
		head, err := anchor.RecoveryHead(ctx, id, r.ClusterID, r.SealID, caseID)
		if err != nil || !head.valid() {
			return ErrVaultAccessClosed
		}
		if r.Recovery.Phase != "" {
			if r.Recovery.Phase == vaultRecoveryFenced && r.Recovery.CaseID == caseID && r.Recovery.IndependentlyFenced == head {
				return nil
			}
			return ErrVaultAccessClosed
		}
		r.Recovery = vaultRecovery{Phase: vaultRecoveryFenced, CaseID: caseID, IndependentlyFenced: head, StartedAt: time.Now().UTC()}
		return j.Store.saveVaultJob(ctx, r)
	})
}

// Restore attempts normal restore only; never force or retry. All outcomes
// after the durable posting checkpoint are closed, including a successful
// restore that needs journal replay or grant rebuild. No phase cuts over.
func (j *VaultJobs) Restore(ctx context.Context, id string, b *VaultBackup, p VaultRestoreProof, evidence VaultRecoveryEvidence,
	target *vault.Client, restoreToken string) (VaultRecoveryAction, error) {
	if j == nil {
		return "", ErrVaultRestore
	}
	var action VaultRecoveryAction
	err := j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		anchor, anchored := j.anchor().(vaultRecoveryDispatchAnchor)
		if !anchored || !r.matchesSite(in) || r.Recovery.CaseID != evidence.CaseID || r.Recovery.Phase != vaultRecoveryFenced ||
			!r.Site.Custody.matches(id, r.SealID, time.Now().UTC()) || r.Site.Challenge != nil ||
			p.OldVolumeUID != in.Status.Vault.Workload.VolumeUID ||
			slices.ContainsFunc(in.Status.Vault.Workload.members(), func(m VaultMember) bool { return m.VolumeUID == p.TargetVolumeUID }) || !r.verifiedSnapshot() || !r.LastGood.Control.Valid() || !b.boundTo(id, r.SealID) || !p.matches(r.LastGood) || target == nil || restoreToken == "" {
			return ErrVaultRestore
		}
		if r.busy(time.Now()) {
			return ErrVaultBusy
		}
		// Use the site-bound scoped reader, not a root or operator-selected
		// store endpoint. Caller-supplied b remains part of the internal proof
		// contract for installation/generation, but does not select the source.
		material, err := r.openMaterial(j.Store.Keys)
		if err != nil {
			return ErrVaultRestore
		}
		backup, err := in.VaultBackupStore(material.Writer, material.Reader)
		if err != nil {
			return ErrVaultRestore
		}
		defer backup.closeIdleConnections()
		// Made and saved before the one restore attempt, so that no crash can
		// leave a restored voter with logins that nobody knows.
		sec, err := j.Store.Secrets(ctx, id)
		if err != nil {
			return ErrVaultRestore
		}
		logins, err := in.prepareRecoveryLogins(j.Store.Keys, sec, evidence.CaseID, material)
		if err != nil || j.Store.saveRecoveryLogins(ctx, sec) != nil {
			return ErrVaultRestore
		}
		independentHead, err := anchor.RecoveryHead(ctx, id, r.ClusterID, r.SealID, evidence.CaseID)
		if err != nil || !independentHead.valid() || independentHead != r.Recovery.IndependentlyFenced {
			return ErrVaultAccessClosed
		}
		var workErr error
		workCtx, cancel := context.WithTimeout(ctx, 70*time.Minute)
		defer cancel()
		action, workErr = r.restore(workCtx, time.Now().UTC(), p.TargetVolumeUID, j.Store.saveVaultJob, func() error {
			if err := backup.restoreIsolated(workCtx, r.LastGood, p, target, restoreToken, func(dispatchCtx context.Context) error {
				// The local posting checkpoint is on the lock-owning DB session.
				// Re-read it after readback and before consuming the independent
				// permit. A locally rolled-back copy cannot reissue that permit.
				checkPosting := func() bool {
					current, err := j.Store.vaultJob(dispatchCtx, id)
					return err == nil && current.matchesSite(in) && current.Recovery == r.Recovery && current.LastGood == r.LastGood
				}
				version := sha256.Sum256([]byte(r.LastGood.Version))
				dispatch := vaultRestoreDispatch{TargetVolumeUID: p.TargetVolumeUID, SnapshotVersionSHA256: hex.EncodeToString(version[:]), SnapshotSHA256: r.LastGood.SHA256}
				return guardVaultRestoreDispatch(dispatchCtx, checkPosting, func() error {
					return anchor.consumeRecoveryDispatch(dispatchCtx, id, r.ClusterID, r.SealID, evidence.CaseID, independentHead, dispatch)
				})
			}); err != nil {
				return err
			}
			if verifyRestoredVault(workCtx, target, logins, r.ClusterID, r.LastGood.Control) != nil ||
				in.useRecoveryLogins(j.Store.Keys, sec, logins, &material) != nil || j.Store.saveRecoveryLogins(workCtx, sec) != nil ||
				r.sealMaterial(j.Store.Keys, material) != nil {
				return ErrVaultRestoreUncertain
			}
			return nil
		}, func() VaultRecoveryAction {
			return r.recoveryAction(evidence, independentHead, func(best, previous VaultJournalHead) bool {
				return backup.walkFence(workCtx, r.ClusterID, best, previous, ignoreVaultFence) == nil
			})
		})
		return workErr
	})
	return action, err
}

func guardVaultRestoreDispatch(ctx context.Context, checkPosting func() bool, consume func() error) error {
	if ctx.Err() != nil || !checkPosting() || consume() != nil || !checkPosting() || ctx.Err() != nil {
		return ErrVaultRestoreUncertain
	}
	return nil
}

func (r *vaultJobRecord) recoveryAction(evidence VaultRecoveryEvidence, independentHead VaultJournalHead, walk func(best, previous VaultJournalHead) bool) VaultRecoveryAction {
	best := evidence.JournalHead
	state := VaultFenceState{
		PortalUntouched: evidence.PortalUntouched, JournalUntouched: evidence.JournalUntouched,
		PortalSequence: r.Head.Sequence, JournalSequence: best.Sequence,
	}
	state.JournalVerified = r.Pending == nil && r.Head.valid() && best.valid() && best == independentHead &&
		best.Sequence >= r.Head.Sequence && walk(best, r.Head)
	return state.Next()
}

func (r *vaultJobRecord) restore(ctx context.Context, now time.Time, volume string, save func(context.Context, *vaultJobRecord) error,
	post func() error, next func() VaultRecoveryAction) (VaultRecoveryAction, error) {
	if r.Recovery.Phase != "" && r.Recovery.Phase != vaultRecoveryFenced {
		return "", ErrVaultAccessClosed
	}
	r.Recovery.Phase, r.Recovery.TargetVolumeUID, r.Recovery.SnapshotVersion = vaultRecoveryPosting, volume, r.LastGood.Version
	if r.Recovery.StartedAt.IsZero() {
		r.Recovery.StartedAt = now
	}
	if err := save(ctx, r); err != nil {
		return "", err
	}
	postErr := post()
	var action VaultRecoveryAction
	switch {
	case postErr == nil:
		action = next()
		r.Recovery.Phase = string(action)
	case errors.Is(postErr, ErrVaultRestoreUncertain):
		r.Recovery.Phase = vaultRecoveryUncertain
	default:
		r.Recovery.Phase = vaultRecoveryStopped
	}
	// Keep the lock-owning session on this bounded best-effort checkpoint.
	// A dead session cannot write and the posting marker stays fenced.
	checkpoint, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := save(checkpoint, r); err != nil {
		return "", ErrVaultRestoreUncertain
	}
	return action, postErr
}
