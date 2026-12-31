package runners

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

// Store serializes each pool's changes on its row. It never calls GitHub or
// Proxmox inside a transaction. Project quota and audit participate in the
// caller's transaction when Create, Change or Delete is called from the API.
type Store struct {
	db         *pgdoc.DB
	pools, vms *pgdoc.Store
	cloud      *cloud.Repo
}

func NewStore(db *pgdoc.DB) *Store {
	return &Store{db: db, pools: db.C("runner_pool"), vms: db.C("runner_vm"), cloud: cloud.NewRepo(db)}
}
func (s *Store) Ensure(ctx context.Context) error {
	if err := s.pools.Ensure(ctx); err != nil {
		return err
	}
	if err := s.vms.Ensure(ctx); err != nil {
		return err
	}
	return s.ensureMeter(ctx)
}

func (s *Store) ensureMeter(ctx context.Context) error {
	if err := s.cloud.Ensure(ctx); err != nil {
		return err
	}
	for _, table := range []string{"project", "organization", "billingProfile", "externalService", "runnerUsageClaim", "runnerUsageCorrection"} {
		if err := s.db.C(table).Ensure(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) List(ctx context.Context, project string) ([]Pool, error) {
	pools := []Pool{}
	err := s.pools.Find(ctx, pgdoc.M{"projectId": project}, &pools)
	return pools, err
}
func (s *Store) Get(ctx context.Context, project, id string) (Pool, error) {
	var p Pool
	ok, err := s.pools.Get(ctx, id, &p)
	if err != nil {
		return Pool{}, err
	}
	if !ok || p.ProjectID != project {
		return Pool{}, ErrNotFound
	}
	return p, nil
}

// NetworkHolder is the ID of a pool that names this project network, "" without one. A paused or empty pool counts.
func (s *Store) NetworkHolder(ctx context.Context, service, network string) (string, error) {
	var p Pool
	_, err := s.pools.FindOne(ctx, pgdoc.M{"serviceId": service, "networkId": network}, &p)
	return p.ID, err
}

// Create is for validated paused pools only. Runs-on labels route work at
// organization scope, so two projects must not share one there.
func (s *Store) Create(ctx context.Context, p Pool) error {
	if p.State != Paused || p.ID == "" || p.Validate() != nil || !p.Binding.valid(p.ProjectID, p.Config, time.Now().UTC()) {
		return ErrBlocked
	}
	return s.db.WithTx(ctx, func(tc context.Context) error {
		name := strings.ToLower(p.Organization + "/" + p.Name)
		if err := s.db.LockXact(tc, "runner-label:"+name); err != nil {
			return err
		}
		var existing []Pool
		if err := s.pools.Find(tc, pgdoc.M{}, &existing); err != nil {
			return err
		}
		for _, other := range existing {
			if strings.EqualFold(other.Organization, p.Organization) && strings.EqualFold(other.Name, p.Name) {
				return ErrConflict
			}
		}
		_, err := s.pools.InsertOne(tc, &p)
		return err
	})
}

func (s *Store) VMs(ctx context.Context, project, id string, jobs bool) ([]VM, error) {
	if _, err := s.Get(ctx, project, id); err != nil {
		return nil, err
	}
	var out []VM
	filter := pgdoc.M{"poolId": id}
	opts := []pgdoc.FindOpt{pgdoc.Sort(pgdoc.DescK("reservedAt", pgdoc.KTime))}
	if jobs {
		filter["job"] = pgdoc.M{"$ne": nil}
		opts = append(opts, pgdoc.Limit(50))
	} else {
		filter["state"] = pgdoc.M{"$ne": Gone}
	}
	err := s.vms.Find(ctx, filter, &out, opts...)
	return out, err
}

// VMCounts are the VMs of a pool that still hold a slot.
type VMCounts struct {
	Starting int `json:"starting"`
	Idle     int `json:"idle"`
	Busy     int `json:"busy"`
	Removing int `json:"removing"`
}

func (c VMCounts) Live() int { return c.Starting + c.Idle + c.Busy + c.Removing }

// Counts reads the VMs of all given pools at once. The caller has checked the project of the pools.
func (s *Store) Counts(ctx context.Context, pools ...Pool) (map[string]VMCounts, error) {
	out := make(map[string]VMCounts, len(pools))
	if len(pools) == 0 {
		return out, nil
	}
	ids := make([]string, len(pools))
	for i, p := range pools {
		ids[i] = p.ID
	}
	var vms []struct {
		PoolID string `json:"poolId"`
		State  string `json:"state"`
	}
	if err := s.vms.Find(ctx, pgdoc.M{"poolId": pgdoc.M{"$in": ids}, "state": pgdoc.M{"$ne": Gone}}, &vms); err != nil {
		return nil, err
	}
	for _, v := range vms {
		c := out[v.PoolID]
		switch v.State {
		case Starting:
			c.Starting++
		case Idle:
			c.Idle++
		case Busy:
			c.Busy++
		default:
			c.Removing++
		}
		out[v.PoolID] = c
	}
	return out, nil
}

// NoteShortage records whether the last pass found room for the pool.
func (s *Store) NoteShortage(ctx context.Context, p Pool, why Shortage) error {
	if p.Shortage == why {
		return nil
	}
	_, err := s.Change(ctx, p.ProjectID, p.ID, func(current *Pool, _ int) error { current.Shortage = why; return nil })
	return err
}

func (s *Store) locked(ctx context.Context, project, id string, fn func(context.Context, *Pool) error) error {
	return s.db.WithTx(ctx, func(tc context.Context) error {
		var p Pool
		ok, err := s.pools.GetForUpdate(tc, id, &p)
		if err != nil {
			return err
		}
		if !ok || p.ProjectID != project {
			return ErrNotFound
		}
		return fn(tc, &p)
	})
}

func (s *Store) live(ctx context.Context, id string) (int, error) {
	n, err := s.vms.Count(ctx, pgdoc.M{"poolId": id, "state": pgdoc.M{"$ne": Gone}})
	return int(n), err
}

// Change is used for management operations, never VM side effects.
func (s *Store) Change(ctx context.Context, project, id string, mutate func(*Pool, int) error) (Pool, error) {
	var out Pool
	err := s.locked(ctx, project, id, func(tc context.Context, p *Pool) error {
		n, err := s.live(tc, id)
		if err != nil {
			return err
		}
		before := *p
		if err := mutate(p, n); err != nil {
			return err
		}
		if p.ID != id || p.ProjectID != project || p.Validate() != nil || n > p.Max {
			return ErrConflict
		}
		if err := s.followStandby(tc, before, *p, time.Now().UTC()); err != nil {
			return err
		}
		out = *p
		_, err = s.pools.Replace(tc, id, p)
		return err
	})
	return out, err
}

// ConfirmSetRemoved is called only after GitHub proves that this exact scale
// set is gone. A delayed response cannot clear a replacement set's cursor.
func (s *Store) ConfirmSetRemoved(ctx context.Context, project, id string, set int64) error {
	_, err := s.Change(ctx, project, id, func(p *Pool, live int) error {
		if set <= 0 || p.ScaleSetID != set || p.State != Paused || p.Control != DeletePool || live != 0 || p.Stored != p.Acknowledged {
			return ErrConflict
		}
		p.forgetSet()
		return nil
	})
	return err
}

// AbandonSet pauses a drained pool without its scale set. It is called only after GitHub proves that the pool's App
// installation or the set itself is gone: nobody can remove the set, or read its queue, again.
func (s *Store) AbandonSet(ctx context.Context, expected Pool) error {
	_, err := s.Change(ctx, expected.ProjectID, expected.ID, func(current *Pool, live int) error {
		if live != 0 || (current.State != Paused && current.State != Draining) || current.Binding.InstallationID != expected.Binding.InstallationID ||
			current.ScaleSetID != expected.ScaleSetID || current.SetCreatePending != expected.SetCreatePending {
			return ErrConflict
		}
		current.forgetSet()
		current.State, current.SetCreatePending = Paused, false
		return nil
	})
	return err
}

// Regrant moves a project's pools to the grant that has just proven the same installation again. An installation ID
// belongs to one App on one organization for good, so pools of any other connection keep their old revision.
func (s *Store) Regrant(ctx context.Context, project string, installation int64, revision string) error {
	_, err := s.pools.SetFields(ctx, pgdoc.M{"projectId": project, "binding.installationId": installation}, pgdoc.M{"binding.grantRevision": revision}, nil)
	return err
}

func (s *Store) VerifySetQuiescent(ctx context.Context, expected Pool) error {
	return s.locked(ctx, expected.ProjectID, expected.ID, func(tc context.Context, current *Pool) error {
		if current.Config != expected.Config || current.Size != expected.Size || current.Binding != expected.Binding || current.ScaleSetID != expected.ScaleSetID || current.SetCreatePending != expected.SetCreatePending || current.Control != expected.Control || current.State != Paused || current.Stored != current.Acknowledged {
			return ErrConflict
		}
		n, err := s.live(tc, current.ID)
		if err != nil {
			return err
		}
		if n != 0 {
			return ErrConflict
		}
		return nil
	})
}

// BeginSetCreate is the durable, one-shot intent. Without a receipt, the
// controller must prove the name is unused before clearing it or retrying.
func (s *Store) BeginSetCreate(ctx context.Context, expected Pool) error {
	_, err := s.Change(ctx, expected.ProjectID, expected.ID, func(current *Pool, live int) error {
		if current.Config != expected.Config || current.Size != expected.Size || current.Binding != expected.Binding || current.ScaleSetID != 0 || current.SetCreatePending || current.State != Paused || current.Control != ResumePool || live != 0 || current.Stored != current.Acknowledged {
			return ErrConflict
		}
		current.SetCreatePending = true
		return nil
	})
	return err
}

// RecordSetCreated checkpoints a successful, positively identified provider
// create without activating the pool. A different or reconfigured pool must
// never adopt this set; no cursor may carry over to a new remote set.
func (s *Store) RecordSetCreated(ctx context.Context, expected Pool, set int64) error {
	if set <= 0 {
		return ErrConflict
	}
	return s.resolveSetCreate(ctx, expected, set)
}

// ClearSetCreate requires a fresh, authorized absence check under the listener lease.
func (s *Store) ClearSetCreate(ctx context.Context, expected Pool) error {
	return s.resolveSetCreate(ctx, expected, 0)
}

// A reconnect of the same installation during the create does not make the set another pool's.
func (s *Store) resolveSetCreate(ctx context.Context, expected Pool, set int64) error {
	_, err := s.Change(ctx, expected.ProjectID, expected.ID, func(current *Pool, live int) error {
		if current.Config != expected.Config || current.Size != expected.Size || !current.Binding.sameInstallation(expected.Binding) || current.ScaleSetID != 0 || !current.SetCreatePending || current.State != Paused || current.Control != ResumePool || live != 0 || current.Stored != current.Acknowledged {
			return ErrConflict
		}
		current.SetCreatePending = false
		if set == 0 {
			return nil
		}
		return current.ReplaceSet(set, live)
	})
	return err
}

// VerifyIdleRemoval proves the pre-deregistration snapshot still names an
// unchanged idle VM in a draining pool.
// Subsequent GitHub writes must still reject a runner that became busy.
func (s *Store) VerifyIdleRemoval(ctx context.Context, expected Pool, v VM) error {
	return s.locked(ctx, expected.ProjectID, expected.ID, func(tc context.Context, current *Pool) error {
		if current.ScaleSetID != expected.ScaleSetID || current.Binding != expected.Binding || current.State != Draining {
			return ErrConflict
		}
		var found VM
		yes, err := s.vms.GetForUpdate(tc, v.ID, &found)
		if err != nil {
			return err
		}
		if !yes || found.PoolID != current.ID || found.State != Idle || !reflect.DeepEqual(found, v) {
			return ErrConflict
		}
		return nil
	})
}

func (s *Store) Delete(ctx context.Context, project, id string) error {
	return s.locked(ctx, project, id, func(tc context.Context, p *Pool) error {
		n, err := s.live(tc, id)
		if err != nil {
			return err
		}
		if p.State != Paused || n != 0 || p.Stored != p.Acknowledged || p.ScaleSetID != 0 || p.SetCreatePending || p.Control == ResumePool {
			return ErrConflict
		}
		_, err = s.pools.DeleteByID(tc, id)
		return err
	})
}

// Admission must be freshly resolved outside SQL for the current pool. The
// placement limit can reduce the target but never raise the customer's max.
type Admission struct {
	Binding                         Binding
	PoolLimit, SiteLimit, Effective int
	ScaleSetID                      int64
	Candidate                       Candidate
	Shortage                        Shortage // why Effective is zero, when that is known
	// VMQualified is the site's S-gate verdict for this provider and candidate.
	// A published tag, GitHub proof, or adequate quota alone cannot set it.
	VMQualified bool
	// OpenUntil ends new work: from then on (or when zero) the listener asks
	// for no jobs and accepts none, but still completes and acknowledges.
	OpenUntil time.Time
}

// ReserveOne serializes site-wide headroom, then rechecks the current pool
// under its row lock. The new STARTING row is itself the durable slot hold.
func (s *Store) ReserveOne(ctx context.Context, project, id string, a Admission) (VM, error) {
	var v VM
	err := s.db.WithTx(ctx, func(tc context.Context) error {
		if err := s.db.LockXact(tc, "runner-site-capacity"); err != nil {
			return err
		}
		return s.locked(tc, project, id, func(tc context.Context, p *Pool) error {
			now := time.Now().UTC()
			if p.State != Active || p.Control != "" || !a.VMQualified || p.ScaleSetID != a.ScaleSetID || p.Activate(a.Binding, a.PoolLimit, now) != nil {
				return ErrBlocked
			}
			total, err := s.vms.Count(tc, pgdoc.M{"state": pgdoc.M{"$ne": Gone}})
			if err != nil {
				return err
			}
			if total >= int64(a.SiteLimit) {
				return Short(ShortSite, "the site's limit of runner VMs", nil)
			}
			n, err := s.live(tc, id)
			if err != nil {
				return err
			}
			v, err = p.Reserve(pgdoc.NewID(), n, a.Effective, now)
			if err != nil {
				return err
			}
			var held []VM
			if err = s.vms.Find(tc, pgdoc.M{"placement.serviceId": p.ServiceID, "placement.node": a.Candidate.Node, "state": pgdoc.M{"$ne": Gone}}, &held); err != nil {
				return err
			}
			v.Placement, err = a.Candidate.place(*p, held)
			if err != nil {
				return err
			}
			if _, err = s.vms.InsertOne(tc, &v); err != nil {
				return err
			}
			if err = s.openStandby(tc, *p, now); err != nil {
				return err
			}
			_, err = s.pools.Replace(tc, id, p)
			return err
		})
	})
	if err != nil {
		return VM{}, err
	}
	return v, nil
}

// Checkpoint never exposes a raw VM document to a client. A delayed worker
// cannot overwrite a later start/finish event, or release an unproven clone.
type Checkpoint struct {
	Step     string
	VMID     int
	UUID     string
	RunnerID int64
}

func (s *Store) Checkpoint(ctx context.Context, project, pool, id string, c Checkpoint) error {
	if err := s.ensureMeter(ctx); err != nil {
		return err
	}
	return s.locked(ctx, project, pool, func(tc context.Context, p *Pool) error {
		var v VM
		ok, err := s.vms.GetForUpdate(tc, id, &v)
		if err != nil {
			return err
		}
		if !ok || v.PoolID != pool {
			return ErrNotFound
		}
		if v.Runtime != "" && c.Step != "expired" {
			return ErrConflict
		} // only the runtime owns release of its registration and address
		switch c.Step {
		case "cloned":
			err = v.RecordClone(c.VMID, c.UUID)
		case "online":
			err = v.Online(c.RunnerID)
		case "deregistered":
			err = v.RetireIdle(c.RunnerID)
		case "deleted":
			err = v.ConfirmDeleted(c.VMID, c.UUID)
		case "expired":
			if !v.Expire(time.Now().UTC()) {
				return ErrConflict
			}
		default:
			return ErrInvalid
		}
		if err != nil {
			return err
		}
		if _, err = s.vms.Replace(tc, id, &v); err != nil {
			return err
		}
		if err := s.archiveJob(tc, *p, v, time.Now().UTC()); err != nil {
			return err
		}
		if p.State == Draining && p.ScaleSetID == 0 && v.State == Gone {
			n, err := s.live(tc, pool)
			if err != nil {
				return err
			}
			p.Drain(n)
			_, err = s.pools.Replace(tc, pool, p)
			return err
		}
		return nil
	})
}

// Session is scoped to exactly one runner scale set by the GitHub adapter.
// Delete must be idempotent (including an already acknowledged message).
type Session interface {
	Poll(ctx context.Context, set, cursor int64, capacity int) (Message, error)
	Delete(ctx context.Context, set, id int64) error
}

// PollOnce uses a renewed lease row, neither an open transaction nor a pinned
// connection, for the long poll. On a crash even after remote ACK the next owner first retries
// that ACK from Stored, then advances the durable cursor in a separate commit.
func (s *Store) PollOnce(ctx context.Context, project, id string, session Session) error {
	return s.WithListener(ctx, project, id, func(work context.Context, p Pool) error {
		err := s.PollLocked(work, p, session)
		if errors.Is(err, ErrNoMessage) {
			return nil
		}
		return err
	})
}

// listenerLease is how long the pool of a replica that died waits for the next one.
const listenerLease = 30 * time.Second

type listenerLockKey struct{}
type listenerLockScope struct {
	store         *Store
	pool, project string
}

// WithListener covers remote session open/close and set changes, not only the
// poll. Contention never opens a second remote session on another replica. The
// context of fn ends before another replica can have the lease.
func (s *Store) WithListener(ctx context.Context, project, id string, fn func(context.Context, Pool) error) error {
	if project == "" || id == "" {
		return ErrNotFound
	}
	if err := s.ensureMeter(ctx); err != nil {
		return err
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	work, release, held, err := lock.New(s.db).HoldWork(ctx, "runner-listener:"+id, listenerLease, 0)
	if err != nil {
		return err
	}
	if !held {
		return ErrLeaseBusy
	}
	defer release()
	p, err := s.Get(work, project, id)
	if err != nil {
		return err
	}
	return fn(context.WithValue(work, listenerLockKey{}, listenerLockScope{s, id, project}), p)
}

func (s *Store) hasListener(ctx context.Context, p Pool) bool {
	return ctx.Value(listenerLockKey{}) == (listenerLockScope{s, p.ID, p.ProjectID})
}

func samePollSnapshot(current, expected Pool) bool {
	return current.ScaleSetID == expected.ScaleSetID && current.Stored == expected.Stored && current.Acknowledged == expected.Acknowledged &&
		current.Binding == expected.Binding && current.Config == expected.Config && current.State == expected.State && current.Control == expected.Control
}

// ObserveSession applies the verified opening statistic, independently of the message cursor.
func (s *Store) ObserveSession(ctx context.Context, p Pool, session *ScaleSession) (Pool, error) {
	if !s.hasListener(ctx, p) || session == nil {
		return Pool{}, ErrConflict
	}
	err := s.locked(ctx, p.ProjectID, p.ID, func(tc context.Context, current *Pool) error {
		if !samePollSnapshot(*current, p) {
			return ErrConflict
		}
		if err := session.observeOpening(current); err != nil {
			return err
		}
		if *current != p {
			saved, err := s.pools.Replace(tc, p.ID, current)
			if err != nil {
				return err
			}
			if !saved {
				return ErrConflict
			}
		}
		p = *current
		return nil
	})
	return p, err
}

// FinishDrain is called after the last VM is gone and GitHub returns an empty poll.
func (s *Store) FinishDrain(ctx context.Context, p Pool) error {
	if !s.hasListener(ctx, p) {
		return ErrConflict
	}
	_, err := s.Change(ctx, p.ProjectID, p.ID, func(current *Pool, live int) error {
		if !samePollSnapshot(*current, p) {
			return ErrConflict
		}
		return current.finishDrain(live)
	})
	return err
}

// PollLocked is for a caller that opened a remote session inside WithListener.
// It returns ErrNoMessage when no delivery was processed.
func (s *Store) PollLocked(ctx context.Context, p Pool, session Session) error {
	if !s.hasListener(ctx, p) {
		return ErrConflict
	}
	return pollMessage(ctx, p, session, s.persistMessage, func(ctx context.Context, p Pool) error {
		_, err := s.Change(ctx, p.ProjectID, p.ID, func(current *Pool, _ int) error { return current.Acknowledge(p.ScaleSetID, p.Stored) })
		return err
	})
}

func pollMessage(ctx context.Context, p Pool, session Session, store func(context.Context, Pool, Message) error, acknowledge func(context.Context, Pool) error) error {
	if p.ScaleSetID <= 0 || session == nil || p.Stored < p.Acknowledged || p.Acknowledged < 0 {
		return ErrBlocked
	}
	if p.Stored == p.Acknowledged {
		if p.State != Active && p.State != Draining {
			return ErrBlocked
		}
		capacity := p.Max
		if p.State == Draining {
			capacity = 0
		}
		m, err := session.Poll(ctx, p.ScaleSetID, p.Acknowledged, capacity)
		if err != nil {
			return err
		}
		if m.ID <= p.Acknowledged || m.ScaleSetID != p.ScaleSetID {
			return ErrConflict
		}
		if err := store(ctx, p, m); err != nil {
			return err
		}
		p.Stored = m.ID
	}
	if err := session.Delete(ctx, p.ScaleSetID, p.Stored); err != nil {
		return err
	}
	return acknowledge(ctx, p)
}

func (s *Store) persistMessage(ctx context.Context, p Pool, m Message) error {
	return s.locked(ctx, p.ProjectID, p.ID, func(tc context.Context, current *Pool) error {
		if !samePollSnapshot(*current, p) {
			return ErrConflict
		}
		// Only load records named by events and previous owners of started jobs.
		var vms []VM
		var matches []pgdoc.M
		for _, e := range m.Started {
			matches = append(matches, pgdoc.M{"runnerName": e.RunnerName}, pgdoc.M{"job.runId": e.RunID, "job.jobId": e.JobID})
		}
		for _, e := range m.Completed {
			matches = append(matches, pgdoc.M{"runnerName": e.RunnerName})
		}
		if len(matches) > 0 {
			if err := s.vms.Find(tc, pgdoc.M{"poolId": p.ID, "$or": matches}, &vms); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		before := *current
		if err := current.Apply(m, vms, now); err != nil {
			return err
		}
		if err := s.followStandby(tc, before, *current, now); err != nil {
			return err
		}
		for i := range vms {
			if saved, err := s.vms.Replace(tc, vms[i].ID, &vms[i]); err != nil {
				return err
			} else if !saved {
				return ErrConflict
			}
			if err := s.archiveJob(tc, *current, vms[i], now); err != nil {
				return err
			}
		}
		saved, err := s.pools.Replace(tc, p.ID, current)
		if err == nil && !saved {
			return ErrConflict
		}
		return err
	})
}
