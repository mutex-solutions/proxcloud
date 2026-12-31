package runners

import (
	"context"
	"reflect"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// ProviderVMs includes unfinished intents and prepared guests. Everything
// except GONE still owns its placement and template reservation.
func (s *Store) ProviderVMs(ctx context.Context, service string) ([]VM, error) {
	var out []VM
	err := s.vms.Find(ctx, pgdoc.M{"placement.serviceId": service, "state": pgdoc.M{"$ne": Gone}}, &out)
	return out, err
}

// WithVMWork serializes provider effects for a ledger row. It verifies scope
// after taking the lock, never trusts an externally supplied VMID, and returns
// a checkpoint bound to the lock's database session, not to a detached tx.
func (s *Store) WithVMWork(ctx context.Context, project, pool, id string, fn func(context.Context, Pool, VM, func(VM, VM) error) error) error {
	if project == "" || pool == "" || id == "" {
		return ErrNotFound
	}
	if err := s.ensureMeter(ctx); err != nil {
		return err
	}
	called := false
	err := s.db.WithTryAdvisoryLock(ctx, "runner-vm:"+id, func(work context.Context) error {
		called = true
		p, err := s.Get(work, project, pool)
		if err != nil {
			return err
		}
		var v VM
		ok, err := s.vms.Get(work, id, &v)
		if err != nil {
			return err
		}
		if !ok || v.ID != id || v.PoolID != p.ID || v.Placement.ServiceID != p.ServiceID {
			return ErrNotFound
		}
		return fn(work, p, v, func(old, next VM) error {
			return s.writeVM(work, p, v, old, next)
		})
	})
	if err == nil && !called {
		return ErrVMPending
	}
	return err
}

// ReleaseUnproven gives back a slot whose clone nobody saw, on the word of an operator who looked in Proxmox. It asks
// Proxmox nothing and removes nothing there. A slot with a known VM is refused: the controller proves its removal.
func (s *Store) ReleaseUnproven(ctx context.Context, id string, now time.Time) error {
	var v VM
	if ok, err := s.vms.Get(ctx, id, &v); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	var p Pool
	if ok, err := s.pools.Get(ctx, v.PoolID, &p); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	return s.WithVMWork(ctx, p.ProjectID, p.ID, id, func(_ context.Context, _ Pool, v VM, write func(VM, VM) error) error {
		if !v.Unproven(now) {
			return ErrConflict
		}
		next := v
		next.State = Gone
		return write(v, next)
	})
}

func (s *Store) writeVM(ctx context.Context, p Pool, owner, old, next VM) error {
	if old.ID != owner.ID || next.ID != owner.ID || old.PoolID != p.ID || next.PoolID != p.ID ||
		old.Placement != owner.Placement || next.Placement != owner.Placement || old.BuildName != owner.BuildName || next.BuildName != owner.BuildName || next.ScaleSetID != owner.ScaleSetID || next.Deadline != old.Deadline || !old.BootAt.IsZero() && next.BootAt != old.BootAt {
		return ErrConflict
	}
	return s.locked(ctx, p.ProjectID, p.ID, func(tc context.Context, fresh *Pool) error {
		var current VM
		ok, err := s.vms.GetForUpdate(tc, owner.ID, &current)
		if err != nil {
			return err
		}
		if !ok || !reflect.DeepEqual(current, old) || fresh.ServiceID != p.ServiceID {
			return ErrConflict
		}
		if next.RetireReason == UnconfirmedRemoval && old.RetireReason != UnconfirmedRemoval &&
			(!fresh.unreachable() || old.State != Idle || old.Job != nil || next.State != Removing) {
			return ErrConflict
		}
		if next.Runtime != "" && next.State == Starting && (fresh.State != Active || fresh.Config != p.Config || fresh.ScaleSetID != p.ScaleSetID || fresh.Binding.InstallationID != p.Binding.InstallationID || fresh.Binding.GroupID != p.Binding.GroupID || fresh.Binding.GrantRevision != p.Binding.GrantRevision) {
			return ErrBlocked
		}
		if next.State == Starting && (fresh.State != Active || fresh.Config != p.Config || fresh.ScaleSetID != p.ScaleSetID) {
			// Allow proof of an already submitted clone to be recorded after
			// drain, but not a new intent or preparation checkpoint.
			if old.VMID == 0 || old.Prepared != next.Prepared || reflect.DeepEqual(old, next) {
				return ErrBlocked
			}
		}
		if reflect.DeepEqual(old, next) {
			return nil
		}
		if _, err := s.vms.Replace(tc, next.ID, &next); err != nil {
			return err
		}
		if err := s.archiveJob(tc, *fresh, next, time.Now().UTC()); err != nil {
			return err
		}
		before := *fresh
		switch {
		case fresh.State == Active && old.RetireReason != BootFailed && next.State == Removing && next.RetireReason == BootFailed:
			fresh.noteBootFailure(time.Now().UTC())
		case old.State == Starting && next.State == Idle && next.Runtime == Registered && fresh.BootFailures > 0:
			fresh.noteBootReady()
		case fresh.State == Draining && fresh.ScaleSetID == 0 && next.State == Gone:
			n, err := s.live(tc, fresh.ID)
			if err != nil {
				return err
			}
			fresh.Drain(n)
		default:
			return nil
		}
		if err := s.followStandby(tc, before, *fresh, time.Now().UTC()); err != nil {
			return err
		}
		_, err = s.pools.Replace(tc, fresh.ID, fresh)
		return err
	})
}

// VerifyVMAdmission runs in the caller's quota transaction immediately before
// a provider write. It checks the exact slot and candidate, not a fresh slot
// against an already charged maximum or a newer slot on a different node.
func (s *Store) VerifyVMAdmission(ctx context.Context, p Pool, id string, a Admission) error {
	if a.VMQualified && a.Effective < 1 {
		return Refused("the site takes no new work: its review or trial has ended", nil)
	}
	return s.locked(ctx, p.ProjectID, p.ID, func(tc context.Context, fresh *Pool) error {
		if fresh.State != Active || fresh.Config != p.Config || fresh.Size != p.Size || fresh.ScaleSetID <= 0 || fresh.ScaleSetID != a.ScaleSetID || fresh.ScaleSetID != p.ScaleSetID ||
			a.Binding.GrantRevision == "" || fresh.Binding.GrantRevision != a.Binding.GrantRevision || !a.VMQualified || a.SiteLimit < 1 || a.Effective < 1 || fresh.Activate(a.Binding, a.PoolLimit, time.Now().UTC()) != nil {
			return ErrBlocked
		}
		var v VM
		ok, err := s.vms.GetForUpdate(tc, id, &v)
		if err != nil {
			return err
		}
		if !ok || v.PoolID != p.ID || v.State != Starting || (v.RunnerID != 0 && v.Runtime != HandoffIntent) || !time.Now().Before(v.Deadline) {
			return ErrBlocked
		}
		place, err := a.Candidate.identity(*fresh)
		if v.VMID == 0 {
			place, err = a.Candidate.place(*fresh, nil)
		}
		if err != nil || v.Placement != place {
			return ErrBlocked
		}
		n, err := s.live(tc, p.ID)
		if err != nil {
			return err
		}
		if n > p.Max {
			return ErrBlocked
		}
		total, err := s.vms.Count(tc, pgdoc.M{"state": pgdoc.M{"$ne": Gone}})
		if err != nil {
			return err
		}
		if total > int64(a.SiteLimit) {
			return ErrBlocked
		}
		return nil
	})
}
