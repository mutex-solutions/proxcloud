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

func advanceVaultFence(ctx context.Context, anchor VaultContinuity, r *vaultJobRecord, b *VaultBackup, e VaultFenceEntry) (VaultJournalHead, error) {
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
		if anchor == nil {
			return VaultJournalHead{}, ErrVaultJournal
		}
		written = anchor.Check(ctx, r.ID, r.ClusterID, r.SealID, head) == nil
		if !written && anchor.Check(ctx, r.ID, r.ClusterID, r.SealID, r.Head) != nil {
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
	if r.Site != nil && (anchor == nil || anchor.Advance(ctx, r.ID, r.ClusterID, r.SealID, r.Head, head) != nil ||
		anchor.Check(ctx, r.ID, r.ClusterID, r.SealID, head) != nil) {
		return VaultJournalHead{}, ErrVaultJournal
	}
	return head, nil
}

func (j *VaultJobs) finishFence(ctx context.Context, r *vaultJobRecord, b *VaultBackup, e VaultFenceEntry, apply func() error) error {
	return r.finishFence(ctx, e, func() (VaultJournalHead, error) {
		return advanceVaultFence(ctx, j.anchor(), r, b, e)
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

// The phases of a recovery case. Each is committed before the next step starts,
// and until the restore is sent its work is safe to repeat. After the restore
// come the three values of VaultRecoveryAction, and then the cutover, which is
// safe to repeat too.
const (
	vaultRecoveryFenced    = "recovery_fenced"   // closed to customers, the old voter still runs
	vaultRecoverySourceOff = "source_stopped"    // no pod uses a Vault disk
	vaultRecoveryClaimed   = "target_claimed"    // the new claim is recorded
	vaultRecoveryStarting  = "starting_target"   // its empty voter starts
	VaultRecoveryReady     = "target_ready"      // the empty voter is proven: RestoreVault may run
	vaultRecoveryPosting   = "restore_posting"   // the snapshot may be on its way
	vaultRecoveryStopped   = "restore_stopped"   // refused before it was sent
	vaultRecoveryUncertain = "restore_uncertain" // sent, or prepared to be sent, and not confirmed
	vaultRecoveryJoining   = "joining_voters"    // three voters: the restored one runs, the others join one after the other
	vaultRecoverySettling  = "settling_projects" // the restored voters are the recorded ones, without the first-start file
	VaultRecoveryBackup    = "taking_backup"     // every project is settled: RestoreVault takes the snapshot
	vaultRecoveryReleasing = "releasing"         // nothing is left but to open the site
	VaultRecoveryFinished  = "finished"          // only an answer: the case is over
)

// vaultRecoveryAnchor is the independent side of a case. It gives the case one
// restore attempt, which nothing in the portal can give back.
type vaultRecoveryAnchor interface {
	recoveryState(ctx context.Context, id, cluster, seal string) (caseID string, spent bool, err error)
	FenceRecovery(ctx context.Context, id, cluster, seal, caseID string) (VaultJournalHead, error)
	RecoveryHead(ctx context.Context, id, cluster, seal, caseID string) (VaultJournalHead, error)
	consumeRecoveryDispatch(ctx context.Context, id, cluster, seal, caseID string, head VaultJournalHead, dispatch vaultRestoreDispatch) error
	checkCase(ctx context.Context, id, cluster, seal, caseID string, head VaultJournalHead) error
	advanceCase(ctx context.Context, id, cluster, seal, caseID string, previous, next VaultJournalHead) error
	endRecovery(ctx context.Context, id, cluster, seal, caseID string, head VaultJournalHead) error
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

func guardVaultRestoreDispatch(ctx context.Context, checkPosting func() bool, consume func() error) error {
	if ctx.Err() != nil || !checkPosting() || consume() != nil || !checkPosting() || ctx.Err() != nil {
		return ErrVaultRestoreUncertain
	}
	return nil
}

// recoveryAction compares the portal's head with the independent one, which the
// case fenced. What else was put back is what the operator said when it opened.
func (r *vaultJobRecord) recoveryAction(walk func(best, previous VaultJournalHead) bool) VaultRecoveryAction {
	best := r.Recovery.IndependentlyFenced
	state := VaultFenceState{
		PortalUntouched: r.Recovery.PortalUntouched, JournalUntouched: r.Recovery.JournalUntouched,
		PortalSequence: r.Head.Sequence, JournalSequence: best.Sequence,
	}
	state.JournalVerified = r.Pending == nil && r.Head.valid() && best.valid() && best.Sequence >= r.Head.Sequence && walk(best, r.Head)
	return state.Next()
}

func (r *vaultJobRecord) restore(ctx context.Context, save func(context.Context, *vaultJobRecord) error,
	post func() error, next func() VaultRecoveryAction) (VaultRecoveryAction, error) {
	if r.Recovery.Phase != VaultRecoveryReady {
		return "", ErrVaultAccessClosed
	}
	r.Recovery.Phase, r.Recovery.TargetVolumeUID, r.Recovery.SnapshotVersion = vaultRecoveryPosting, r.Recovery.Target.VolumeUID, r.Recovery.Source.Version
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
