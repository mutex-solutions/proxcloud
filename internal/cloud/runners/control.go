package runners

import (
	"context"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

type DrainReason string

const (
	DrainPublicGroup              DrainReason = "github_public_group"
	DrainInstallationLost         DrainReason = "github_installation_lost"
	DrainInstallationDisconnected DrainReason = "github_installation_disconnected"
	DrainSetRemoved               DrainReason = "github_scale_set_removed"
	DrainProjectDisabled          DrainReason = "project_disabled"
	DrainBillingSuspended         DrainReason = "billing_suspended"
)

// ObserveDrainPolicy changes state only for a confirmed observation. The
// caller never feeds it network errors or rate limits. Resume stays manual.
func (p *Pool) ObserveDrainPolicy(live int, reason DrainReason) {
	if p.State != Active && p.State != Draining {
		return
	}
	if reason == "" {
		p.InstallationLosses = 0
		return
	}
	if reason == DrainInstallationLost || reason == DrainSetRemoved {
		p.InstallationLosses = min(p.InstallationLosses+1, 2)
		if p.InstallationLosses == 2 && reason == DrainInstallationLost {
			reason = DrainInstallationDisconnected
		}
	} else {
		p.InstallationLosses = 0
	}
	p.Drain(live)
	p.DrainReason = reason
}

// unreachable reports that GitHub has confirmed twice that the pool's registrations cannot be reached again: its App
// installation or its scale set is gone. Its VMs are then removed on the proof of the host alone.
func (p Pool) unreachable() bool { return p.State == Draining && p.InstallationLosses == 2 }

type PoolControl string

const (
	ResumePool PoolControl = "RESUME_PENDING"
	DeletePool PoolControl = "DELETE_PENDING"
)

// RequestResume records an authorized intent, not a GitHub write or activation.
func (p *Pool) RequestResume(live int) error {
	if p.State != Paused || live != 0 || p.Stored != p.Acknowledged || p.SetCreatePending || p.Control != "" && p.Control != ResumePool {
		return ErrConflict
	}
	p.Control = ResumePool
	return nil
}

// RequestDelete retains max quota until the exact set is removed and the
// transaction deleting local state succeeds. Project teardown may request
// this while VMs are still draining; explicit API delete is quiescent only.
func (p *Pool) RequestDelete(live int, teardown bool) error {
	if live < 0 || p.SetCreatePending || !teardown && (p.State != Paused || live != 0 || p.Stored != p.Acknowledged || p.Control != "" && p.Control != DeletePool) {
		return ErrConflict
	}
	p.Drain(live)
	p.Control = DeletePool
	return nil
}

// FinishResume only activates the exact set already owned by the ledger. A
// site verdict can verify that set; it cannot supply or replace its identity.
func (p *Pool) FinishResume(live int, a Admission, now time.Time) error {
	if p.Control != ResumePool || p.State != Paused || live != 0 || p.Stored != p.Acknowledged || p.SetCreatePending ||
		p.ScaleSetID <= 0 || a.ScaleSetID != p.ScaleSetID || !a.VMQualified || a.Effective < 1 || a.SiteLimit < 1 ||
		p.Binding.GrantRevision == "" || p.Binding.GrantRevision != a.Binding.GrantRevision {
		return ErrBlocked
	}
	if err := a.Candidate.Check(*p); err != nil {
		return err
	}
	if err := p.Activate(a.Binding, a.PoolLimit, now); err != nil {
		return err
	}
	p.Control = ""
	p.DrainReason = ""
	p.InstallationLosses = 0
	return nil
}

type installationRetry struct {
	Until time.Time `json:"until"`
}

// InstallationRetryUntil reads the shared GitHub hold for an installation.
func (s *Store) InstallationRetryUntil(ctx context.Context, installation int64) (time.Time, error) {
	var retry installationRetry
	_, err := s.db.C("runner_installation_retry").Get(ctx, strconv.FormatInt(installation, 10), &retry)
	return retry.Until, err
}

// HoldInstallation extends a GitHub hold. A shorter delay cannot replace a longer one. GitHub's limits end within an hour:
// a wrong header must not stop the installation for days.
func (s *Store) HoldInstallation(ctx context.Context, installation int64, until time.Time) error {
	if latest := time.Now().Add(6 * time.Hour); until.After(latest) {
		until = latest
	}
	store := s.db.C("runner_installation_retry")
	if err := store.Ensure(ctx); err != nil {
		return err
	}
	id := strconv.FormatInt(installation, 10)
	return s.db.WithTx(ctx, func(tc context.Context) error {
		if err := s.db.LockXact(tc, "runner-installation-retry:"+id); err != nil {
			return err
		}
		current, err := s.InstallationRetryUntil(tc, installation)
		if err != nil || !until.After(current) {
			return err
		}
		return store.Upsert(tc, id, installationRetry{Until: until.UTC()})
	})
}

// RunnerWork returns a bounded keyset page of watched states. Paused pools
// without a command or a recorded set have no effects left to reconcile.
func (s *Store) RunnerWork(ctx context.Context, after string, limit int) ([]PoolWork, error) {
	if limit < 1 || limit > ControllerPage {
		return nil, ErrInvalid
	}
	filter := pgdoc.M{
		"binding.installationId": pgdoc.M{"$gt": 0},
		"$or": []pgdoc.M{
			{"state": pgdoc.M{"$in": []string{Active, Draining, Blocked}}},
			{"control": pgdoc.M{"$in": []string{string(ResumePool), string(DeletePool)}}},
			{"state": Paused, "scaleSetId": pgdoc.M{"$gt": 0}}, // includes old rows with an unacknowledged message
		},
	}
	if after != "" {
		filter["_id"] = pgdoc.M{"$gt": after}
	}
	var pools []Pool
	if err := s.pools.Find(ctx, filter, &pools, pgdoc.Sort(pgdoc.Asc("_id")), pgdoc.Limit(int64(limit))); err != nil {
		return nil, err
	}
	vms, err := s.Counts(ctx, pools...)
	if err != nil {
		return nil, err
	}
	out := make([]PoolWork, 0, len(pools))
	for _, p := range pools {
		n := vms[p.ID]
		out = append(out, PoolWork{PoolID: p.ID, ProjectID: p.ProjectID, InstallationID: p.Binding.InstallationID, Pending: n.Starting+n.Removing > 0})
	}
	return out, nil
}
