package platformlife

import (
	"context"
	"errors"
	"io"
	"time"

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
	return j.Store.withVaultJob(ctx, id, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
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
	return j.Store.withVaultJob(ctx, id, func(ctx context.Context, _ *Installation, r *vaultJobRecord) error {
		if r == nil || !b.boundTo(id, r.SealID) || !r.Head.valid() || r.Recovery.Phase != "" || r.Site != nil && j.continuity == nil {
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

func (j *VaultJobs) finishFence(ctx context.Context, r *vaultJobRecord, b *VaultBackup, e VaultFenceEntry, apply func() error) error {
	return r.finishFence(ctx, e, func() (VaultJournalHead, error) {
		head, err := b.AppendFence(ctx, r.ClusterID, r.Head, e)
		if err != nil || b.WalkFence(ctx, r.ClusterID, head, ignoreVaultFence) != nil {
			return VaultJournalHead{}, ErrVaultJournal
		}
		// Stage and verify the bucket record, then advance independent
		// authority before any live mutation. An uncertain CAS leaves the
		// protected intent closed; never rewind the anchor on retry.
		if r.Site != nil && (j.continuity == nil || j.continuity.Advance(ctx, r.ID, r.ClusterID, r.SealID, r.Head, head) != nil) {
			return VaultJournalHead{}, ErrVaultJournal
		}
		return head, nil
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

// Export uses the protected receipt and head, not caller-selected metadata.
// A streamed body only earns a receipt after successful completion and a
// durable write on the same lock-owning session. Caller must authorize and
// durably audit export before it starts streaming.
func (j *VaultJobs) Export(ctx context.Context, id string, b *VaultBackup, dst io.Writer) (VaultExportReceipt, error) {
	var receipt VaultExportReceipt
	if j == nil || dst == nil {
		return receipt, ErrVaultExport
	}
	err := j.Store.withVaultJob(ctx, id, func(ctx context.Context, _ *Installation, r *vaultJobRecord) error {
		if r == nil || r.closed() || !r.verifiedSnapshot() || !b.boundTo(id, r.SealID) {
			return ErrVaultAccessClosed
		}
		if r.busy(time.Now()) {
			return ErrVaultBusy
		}
		x, err := b.export(ctx, r.LastGood, r.Head, r.LastGoodHead, vaultMaxSnapshot, dst)
		if err != nil {
			return ErrVaultExport
		}
		r.LastExport = x
		if err := j.Store.saveVaultJob(ctx, r); err != nil {
			return err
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
	PortalUntouched, JournalUntouched bool
	JournalHead                       VaultJournalHead
}

const (
	vaultRecoveryPosting   = "restore_posting"
	vaultRecoveryStopped   = "restore_stopped"
	vaultRecoveryUncertain = "restore_uncertain"
)

// Restore attempts normal restore only; never force or retry. All outcomes
// after the durable posting checkpoint are closed, including a successful
// restore that needs journal replay or grant rebuild. No phase cuts over.
func (j *VaultJobs) Restore(ctx context.Context, id string, b *VaultBackup, p VaultRestoreProof, evidence VaultRecoveryEvidence,
	target snapshotRestorer, restoreToken string) (VaultRecoveryAction, error) {
	if j == nil {
		return "", ErrVaultRestore
	}
	var action VaultRecoveryAction
	err := j.Store.withVaultJob(ctx, id, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if !r.matchesSite(in) || !r.Site.Custody.matches(id, r.SealID, time.Now().UTC()) || r.Site.Challenge != nil ||
			p.OldVolumeUID != in.Status.Vault.Workload.VolumeUID || !r.verifiedSnapshot() || !b.boundTo(id, r.SealID) || !p.matches(r.LastGood) || target == nil || restoreToken == "" {
			return ErrVaultRestore
		}
		if r.busy(time.Now()) {
			return ErrVaultBusy
		}
		var workErr error
		workCtx, cancel := context.WithTimeout(ctx, 65*time.Minute)
		defer cancel()
		action, workErr = r.restore(workCtx, time.Now().UTC(), p.TargetVolumeUID, j.Store.saveVaultJob, func() error {
			return b.RestoreIsolated(workCtx, r.LastGood, p, target, restoreToken)
		}, func() VaultRecoveryAction {
			best := evidence.JournalHead
			state := VaultFenceState{
				PortalUntouched: evidence.PortalUntouched, JournalUntouched: evidence.JournalUntouched,
				PortalSequence: r.Head.Sequence, JournalSequence: best.Sequence,
			}
			state.JournalVerified = r.Pending == nil && r.Head.valid() && best.valid() &&
				best.Sequence >= r.Head.Sequence && b.walkFence(workCtx, r.ClusterID, best, r.Head, ignoreVaultFence) == nil
			return state.Next()
		})
		return workErr
	})
	return action, err
}

func (r *vaultJobRecord) restore(ctx context.Context, now time.Time, volume string, save func(context.Context, *vaultJobRecord) error,
	post func() error, next func() VaultRecoveryAction) (VaultRecoveryAction, error) {
	if r.Recovery.Phase != "" {
		return "", ErrVaultAccessClosed
	}
	r.Recovery = vaultRecovery{Phase: vaultRecoveryPosting, TargetVolumeUID: volume, SnapshotVersion: r.LastGood.Version, StartedAt: now}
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
