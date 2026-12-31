package metal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// ServicePort is the port VM of a machine in maintenance (pve.MetalPort).
type ServicePort interface {
	EnsurePort(context.Context) error
	SetStage(context.Context, string) error
	Observe(context.Context) (pve.MetalPortObservation, error)
	Delete(context.Context) error
}

// Maintainer runs the machine jobs (durablejobs.MetalMachine): one job per maintenance, one step per run. A step is
// saved before the next begins, and a request to the engine is saved before it leaves, so a run that stops anywhere is
// followed by one that reads what became of it.
type Maintainer struct {
	Store   *Store
	Jobs    *durablejobs.Store
	Engine  *ironic.Client
	Wiring  Wiring
	Network ServiceNetwork
	Decrypt func(string) string // of the BMC password
	// Qualified refuses a machine whose Proxmox node may carry no wire now.
	Qualified func(context.Context, Machine) error
	// Port is the machine's port VM in this maintenance. off is asked again right before the port opens.
	Port func(ctx context.Context, m Machine, h Maintenance, off func(context.Context) error) (ServicePort, error)

	Lease, Poll time.Duration
	Wait        time.Duration // between two looks at work that is under way
	Workers     int
	Log         *slog.Logger
}

// Begin prepares an enrolled machine (no evidence) or releases a quarantined one, which then goes through every step
// again. It answers before any of them.
func (r *Maintainer) Begin(ctx context.Context, id, evidence, actor string) (Maintenance, bool, error) {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return Maintenance{}, false, err
	}
	m, err := r.Store.Machine(ctx, id)
	if err != nil {
		return Maintenance{}, false, err
	}
	if m.StockState != StockPreparing {
		if err := r.Qualified(ctx, m); err != nil {
			return Maintenance{}, false, err
		}
	}
	return r.Store.beginMaintenance(ctx, r.Jobs, r.Wiring, r.Network, id, evidence, actor)
}

// Run works on the jobs until ctx ends.
func (r *Maintainer) Run(ctx context.Context) {
	pause := func(d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
	var group sync.WaitGroup
	for range max(r.Workers, 1) {
		group.Go(func() {
			for ctx.Err() == nil {
				did, err := r.RunOnce(ctx)
				if err != nil && ctx.Err() == nil {
					r.Log.Warn("metal machine job", "err", err)
				}
				if !did {
					pause(r.Poll)
				}
			}
		})
	}
	group.Go(func() {
		for ctx.Err() == nil {
			if err := r.sweep(ctx); err != nil && ctx.Err() == nil {
				r.Log.Warn("metal machine jobs: look for dead ones", "err", err)
			}
			pause(time.Minute)
		}
	})
	group.Wait()
}

// sweep starts a job again whose attempts were spent by processes that stopped: a machine never stays half way.
func (r *Maintainer) sweep(ctx context.Context) error {
	rows, err := r.Store.db.Pool.Query(ctx, `SELECT j.id::text FROM durable_job j JOIN metal_maintenance m ON j.key=m.machine_id||'/'||m.generation
WHERE j.kind=$1 AND j.state='dead' AND j.last_error='lease_expired' AND m.ended_at IS NULL LIMIT 100`, durablejobs.MetalMachine)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		err := r.Jobs.Replay(ctx, id, "metal machine runner", "the machine is not finished", func(*durablejobs.Job) error { return nil })
		if err != nil && !errors.Is(err, durablejobs.ErrReplay) { // ErrReplay: another replica was first
			return err
		}
	}
	return nil
}

// What a step answers besides nil (finished) and an error (look again later, up to the step's limit).
type (
	waiting string // for work that is under way, or for the operator
	refusal string // quarantine
	goTo    string // another step
)

func (w waiting) Error() string { return string(w) }
func (r refusal) Error() string { return string(r) }
func (g goTo) Error() string    { return "go to " + string(g) }

func refuse(format string, a ...any) error { return refusal(fmt.Sprintf(format, a...)) }

type machineRun struct {
	*Maintainer
	job *durablejobs.Job
	m   *Maintenance
	mc  Machine
}

type machineStep struct {
	run   func(*machineRun, context.Context) error
	next  string
	limit time.Duration // 0: no end, the step ends by itself or waits for the operator
}

// RunOnce claims at most one job and runs one step of it.
func (r *Maintainer) RunOnce(ctx context.Context) (bool, error) {
	j, err := r.Jobs.ClaimKinds(ctx, r.Lease, []string{durablejobs.MetalMachine})
	if err != nil || j == nil {
		return false, err
	}
	var p machinePayload
	if err := durablejobs.DecodePayload(j.Payload, &p, 0); err != nil {
		return true, j.RejectPayload(ctx, r.Jobs, r.Log, err)
	}
	renew := func(ctx context.Context) error { return r.Jobs.Renew(ctx, j, r.Lease) }
	return true, durablejobs.WithLease(ctx, r.Lease, renew, func(work context.Context) error { return r.step(work, j, p) })
}

func (r *Maintainer) step(ctx context.Context, j *durablejobs.Job, p machinePayload) error {
	m, err := scanMaintenance(r.Store.db.Pool.QueryRow(ctx, maintenances+` WHERE machine_id=$1 AND generation=$2`, p.MachineID, p.Generation))
	if errors.Is(err, ErrNotFound) || err == nil && m.EndedAt != nil {
		return r.Jobs.Complete(ctx, j, nil)
	}
	if err != nil {
		return err
	}
	mc, err := r.Store.Machine(ctx, p.MachineID)
	if err != nil {
		return err
	}
	def, ok := machineSteps[m.Step]
	if !ok { // of a newer release
		return r.Jobs.Defer(ctx, j, time.Minute, "unknown_step")
	}
	run := &machineRun{r, j, &m, mc}
	err = def.run(run, ctx)
	ack := context.WithoutCancel(ctx)
	if durablejobs.LeaseLost(ctx) {
		return durablejobs.ErrLeaseLost
	}
	if ctx.Err() != nil { // stopping: the next process goes on from what is saved
		return r.Jobs.Defer(ack, j, 0, "stopping")
	}
	var to goTo
	var no refusal
	switch {
	case err == nil && def.next == stepAvailable:
		r.Log.Info("metal machine is stock", "machine", m.MachineID, "generation", m.Generation)
		return r.Jobs.Complete(ack, j, func(ctx context.Context) error { return r.Store.publishStock(ctx, m) })
	case err == nil && def.next == stepQuarantined:
		m.enter(def.next)
		return r.Jobs.Complete(ack, j, func(ctx context.Context) error { return r.Store.saveMaintenance(ctx, m) })
	case err == nil:
		m.enter(def.next)
	case errors.As(err, &to):
		m.enter(string(to))
	case errors.As(err, &no):
		m.fail(string(no))
	default:
		return run.later(ack, def, err)
	}
	if m.Step == stepFailOff {
		r.Log.Warn("metal machine goes to quarantine", "machine", m.MachineID, "generation", m.Generation, "reason", m.Reason)
	}
	if err := run.save(ack); err != nil {
		return err
	}
	return r.Jobs.Defer(ack, j, 0, "next_step")
}

// later saves what the step waits for and looks again, until the step's time is over.
func (r *machineRun) later(ctx context.Context, def machineStep, err error) error {
	var w waiting
	var conflict *pve.ConflictError
	why := "the engine or Proxmox did not answer as expected; the log of the API has the error"
	switch {
	case errors.As(err, &w):
		why = string(w)
	case errors.Is(err, ErrConflict):
		why = err.Error()
	case errors.As(err, &conflict):
		why = conflict.Error()
	}
	if why != string(w) {
		r.Log.Warn("metal machine step, will retry", "machine", r.m.MachineID, "step", r.m.Step, "err", err)
	}
	if def.limit > 0 && time.Since(r.m.Since) > def.limit {
		r.m.fail(fmt.Sprintf("step %s took longer than %s: %s", r.m.Step, def.limit, why))
		if err := r.save(ctx); err != nil {
			return err
		}
		return r.Jobs.Defer(ctx, r.job, 0, "next_step")
	}
	if r.m.Waiting != why {
		r.m.Waiting = why
		if err := r.save(ctx); err != nil {
			return err
		}
	}
	return r.Jobs.Defer(ctx, r.job, r.Wait, "waiting")
}

// save commits the maintenance while this run still owns the job. Quarantine shows from the moment the machine's power
// was dealt with, not only once its port is gone.
func (r *machineRun) save(ctx context.Context) error {
	return r.Jobs.Checkpoint(ctx, r.job, func(ctx context.Context) error {
		if r.m.Step == stepFailPort {
			if err := r.Store.quarantineMaintenance(ctx, *r.m); err != nil {
				return err
			}
		}
		return r.Store.saveMaintenance(ctx, *r.m)
	})
}

func (m *Maintenance) enter(step string) {
	m.Step, m.Since, m.Waiting = step, time.Now().UTC(), ""
	m.work.Sent, m.work.Mark, m.work.Tries = nil, "", 0
}

func (m *Maintenance) fail(reason string) {
	m.Reason = reason
	m.enter(stepFailOff)
}

// ask saves that a request is about to leave. mark is what tells its result from an older one.
func (r *machineRun) ask(ctx context.Context, mark string) error {
	now := time.Now().UTC()
	r.m.work.Sent, r.m.work.Mark = &now, mark
	return r.save(ctx)
}

// again counts a request that has to be sent once more.
func (r *machineRun) again(ctx context.Context, tries int, failure string) error {
	if r.m.work.Tries >= tries {
		return refusal(failure)
	}
	r.m.work.Tries++
	r.m.work.Sent = nil
	return r.save(ctx)
}

func portUp(o pve.MetalPortObservation) bool {
	return o.Stage == pve.PortService && o.Running && o.Forwarding
}
