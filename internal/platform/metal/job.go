package metal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// ServicePort is the port VM of a machine (pve.MetalPort) on the service network.
type ServicePort interface {
	EnsurePort(context.Context) error
	SetStage(context.Context, string) error
	Observe(context.Context) (pve.MetalPortObservation, error)
	Delete(context.Context) error
}

// CustomerPort is the port VM of a rental, on its project's network.
type CustomerPort interface {
	ServicePort
	// Seen samples the wire for a moment: the machine used the leased address, and its gateway answered it.
	Seen(context.Context) (machine, gateway bool, err error)
}

// RentalRows is what makes a delivered rental count and cost. Its calls join the transaction in ctx, so the row and the
// checkpoint that starts or ends it are one. EndRow does nothing for a rental that was never delivered. ResumeRow starts a
// new row after EndRow, for a rental that came back from quarantine.
type RentalRows interface {
	WriteRow(ctx context.Context, l Lease, m Machine, b NetworkBinding, at time.Time) error
	ResumeRow(ctx context.Context, l Lease, m Machine, b NetworkBinding, at time.Time) error
	EndRow(ctx context.Context, l Lease, at time.Time) error
}

// Maintainer runs the machine jobs (durablejobs.MetalMachine): one job per maintenance, one step per run. A step is
// saved before the next begins, and a request to the engine is saved before it leaves, so a run that stops anywhere is
// followed by one that reads what became of it.
type Maintainer struct {
	Store     *Store
	Jobs      *durablejobs.Store
	Engine    *ironic.Client
	Wiring    Wiring
	Network   ServiceNetwork
	Decrypt   func(string) string // of the BMC password
	Hosts     *HostSite
	HostMedia *HostMedia
	Fleet     FleetReader
	// Qualified refuses a machine whose Proxmox node may carry no wire now.
	Qualified func(context.Context, Machine) error
	// Port is the machine's port VM in this maintenance. off is asked again right before the port opens.
	Port func(ctx context.Context, m Machine, h Maintenance, off func(context.Context) error) (ServicePort, error)

	// For rentals. Customer is the port VM of the lease. off is asked again right before it opens.
	Customer func(ctx context.Context, m Machine, b NetworkBinding, off func(context.Context) error) (CustomerPort, error)
	// Renew deletes the closed port VM of a quarantined rental, once a new one may open.
	Renew  func(ctx context.Context, leaseID string) error
	Rows   RentalRows
	Images map[string]ironic.Image // by slug, as approved in the site file
	ISO    *ISO                    // nil: no installation from a customer's ISO
	DNS    []string

	Check       time.Duration // how old a comparison of the engine's records may be when a request leaves
	records     records
	Lease, Poll time.Duration
	Wait        time.Duration // between two looks at work that is under way
	Workers     int
	Log         *slog.Logger
}

// Begin prepares an enrolled machine (no evidence). With evidence it releases a quarantined one, or takes one out of
// stock: that one goes through every step again. The machine of a rental whose return was authorized goes on with that
// return. It answers before any step.
func (r *Maintainer) Begin(ctx context.Context, id, evidence, actor string) (Maintenance, bool, error) {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return Maintenance{}, false, err
	}
	if err := refuseHost(r.Store.db.Pool.QueryRow(ctx, isHost, id)); err != nil {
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
	if evidence != "" {
		l, err := lease(r.Store.db.Pool.QueryRow(ctx, leases+` WHERE machine_id=$1 AND assignment_mode='rental' AND `+activeLease, id))
		if err == nil {
			return r.takeBack(ctx, l.ID, evidence, actor)
		}
		if !errors.Is(err, ErrNotFound) {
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
			err := errors.Join(r.sweep(ctx), r.compareRecords(ctx, time.Minute/2))
			if r.Hosts == nil || r.Port != nil {
				err = errors.Join(err, r.sweepReturns(ctx), r.sweepRentals(ctx), r.sweepISOOrders(ctx))
			}
			if err != nil && ctx.Err() == nil {
				r.Log.Warn("metal machine jobs: look for work that stopped", "err", err)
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
	job  *durablejobs.Job
	m    *Maintenance
	mc   Machine
	l    Lease // of m.LeaseID
	host *Host
}

type machineStep struct {
	run   func(*machineRun, context.Context) error
	next  string
	limit time.Duration // 0: no end, the step ends by itself or waits for the operator
	opt   stepOpt
	// commit joins the transaction that saves the end of the step.
	commit func(*machineRun, context.Context) error
}

type stepOpt int

const (
	// always: the step only switches off, isolates, watches or repairs the engine's record. It also runs while the records
	// of the engine and the portal disagree.
	always stepOpt = 1 << iota
	// enabled: the step waits while the project is not enabled.
	enabled
	// repairs: the step gives the engine a lost record again. The fence does not hold it when it began behind the fence.
	repairs
)

// ended are the steps after the last one. The job is done and the maintenance says how.
var ended = []string{stepAvailable, stepQuarantined, stepDelivered, stepAdopted, stepAdoptFailed, stepSwitched, stepSwitchFailed, stepHostChecked, stepHostInstalled}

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
	run := &machineRun{Maintainer: r, job: j, m: &m, mc: mc}
	h, err := r.Store.Host(ctx, p.MachineID)
	switch {
	case err == nil:
		if r.Hosts == nil || r.Fleet == nil || h.ServiceID != r.Wiring.ServiceID || mc.Identity.Site != r.Wiring.Site {
			return r.Jobs.Defer(ctx, j, time.Minute, "hosts_disabled")
		}
		run.host = &h
		if m.Step == stepFailOff {
			def.next = stepQuarantined // hosts have no port to isolate
		}
	case !errors.Is(err, ErrNotFound):
		return err
	case r.Hosts != nil && r.Port == nil:
		return r.Jobs.Defer(ctx, j, time.Minute, "rentals_disabled")
	}
	ack := context.WithoutCancel(ctx)
	if m.LeaseID != "" {
		if run.l, err = r.Store.Lease(ctx, m.LeaseID); err != nil {
			return err
		}
		if run.l.State == Returning && strings.HasPrefix(m.Step, installing) {
			m.enter(stepReturnClose) // cancelled: nothing of the installation goes on
			if err := run.save(ack); err != nil {
				return err
			}
			return r.Jobs.Defer(ack, j, 0, "next_step")
		}
		// The customer no longer has the machine. A request that has left is followed to its end first: nothing may switch
		// the machine while a return isolates it.
		if run.l.State != HandoverVerified && strings.HasPrefix(m.Step, switching) && m.work.Sent == nil {
			m.Reason = "the rental ended or was quarantined"
			return run.finish(ack, machineStep{next: stepSwitchFailed})
		}
	}
	why, err := run.held(ctx, def)
	if err == nil && why != "" {
		return run.hold(ack, why)
	}
	if strings.HasPrefix(m.Waiting, heldBecause) { // the step's time starts now
		m.Since, m.Waiting = time.Now().UTC(), ""
	}
	if err == nil {
		err = def.run(run, ctx)
	}
	if durablejobs.LeaseLost(ctx) {
		return durablejobs.ErrLeaseLost
	}
	if ctx.Err() != nil { // stopping: the next process goes on from what is saved
		return r.Jobs.Defer(ack, j, 0, "stopping")
	}
	var to goTo
	var no refusal
	switch {
	case err == nil:
		return run.finish(ack, def)
	case errors.As(err, &to):
		m.enter(string(to))
	case errors.As(err, &no):
		return run.fail(ack, no)
	default:
		return run.later(ack, def, err)
	}
	if err := run.save(ack); err != nil {
		return err
	}
	return r.Jobs.Defer(ack, j, 0, "next_step")
}

func (r *machineRun) fail(ctx context.Context, why refusal) error {
	r.m.fail(string(why))
	if r.m.Step == stepFailOff || r.m.Step == stepHostStop {
		r.Log.Warn("metal machine goes to quarantine", "machine", r.m.MachineID, "generation", r.m.Generation, "reason", r.m.Reason)
	}
	if err := r.save(ctx); err != nil {
		return err
	}
	return r.Jobs.Defer(ctx, r.job, 0, "next_step")
}

// finish saves the end of a step together with what the step commits.
func (r *machineRun) finish(ctx context.Context, def machineStep) error {
	next := *r.m
	next.enter(def.next)
	last := slices.Contains(ended, def.next)
	save := r.Jobs.Checkpoint
	if last {
		save = r.Jobs.Complete
	}
	err := save(ctx, r.job, func(ctx context.Context) error {
		if def.commit != nil {
			if err := def.commit(r, ctx); err != nil {
				return err
			}
		}
		if err := r.Store.saveMaintenance(ctx, next); err != nil || !last || (def.next == stepQuarantined && r.host == nil) {
			return err
		}
		return r.Store.endMaintenance(ctx, next)
	})
	var no refusal
	if errors.As(err, &no) {
		return r.fail(ctx, no)
	}
	if errors.Is(err, ErrConflict) { // a return came first, or the project is not enabled: the next run sees it
		if why, _ := r.held(ctx, def); why != "" {
			return r.hold(ctx, why)
		}
		return r.later(ctx, def, err)
	}
	if err != nil {
		return err
	}
	if last {
		r.Log.Info("metal machine job is done", "machine", r.m.MachineID, "generation", r.m.Generation, "result", def.next)
		return nil
	}
	return r.Jobs.Defer(ctx, r.job, 0, "next_step")
}

const heldBecause = "on hold: "

// hold waits without an end: the step's time starts when the hold is over.
func (r *machineRun) hold(ctx context.Context, why string) error {
	r.m.Since = time.Now().UTC()
	return r.later(ctx, machineStep{}, waiting(heldBecause+why))
}

// held says why a request must not leave now. One that has left is followed to its end, but not past the fence.
func (r *machineRun) held(ctx context.Context, def machineStep) (string, error) {
	// Before every step: a saved one may be from before a restore. An engine that does not answer holds back only what
	// needs its records, once this process has compared the marks.
	unread := r.compareRecords(ctx, r.Check)
	why, err := r.Store.Held(ctx)
	if err != nil && ctx.Err() == nil { // the step's time stands still too: its end would be a power-off
		r.Log.Warn("metal machine step waits: the restore check failed", "machine", r.m.MachineID, "step", r.m.Step, "err", err)
		return "the marks of the portal and the engine could not be compared", nil
	}
	if err == nil && why != "" && def.opt&repairs != 0 {
		var f fence
		if f, err = r.Store.fence(ctx); err == nil && (!f.Closed || r.m.StartedAt.After(*f.ClosedAt)) {
			why = ""
		}
	}
	if err != nil || why != "" {
		return why, err
	}
	if r.m.work.Sent != nil {
		return "", nil
	}
	if def.opt&enabled != 0 {
		on, err := r.Store.projectEnabled(ctx, r.l.ProjectID)
		if err != nil {
			return "", err
		}
		if !on {
			return "the project is not enabled", nil
		}
	}
	if def.opt&always != 0 {
		return "", nil
	}
	if unread != nil {
		return "", unread
	}
	if len(r.Disagreements()) > 0 {
		return "the records of the engine and the portal disagree. GET /metal/stock names the machines", nil
	}
	return "", nil
}

// later saves what the step waits for and looks again, until the step's time is over.
func (r *machineRun) later(ctx context.Context, def machineStep, err error) error {
	var w waiting
	var conflict *pve.ConflictError
	var refused *httpx.HTTPError
	why := "the engine or Proxmox did not answer as expected; the log of the API has the error"
	switch {
	case errors.As(err, &w):
		why = string(w)
	case errors.Is(err, ErrConflict):
		why = err.Error()
	case errors.As(err, &conflict):
		why = conflict.Error()
	case errors.As(err, &refused): // the checks before a port opens
		why = refused.Msg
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

// save commits the maintenance while this run still owns the job.
func (r *machineRun) save(ctx context.Context) error {
	return r.Jobs.Checkpoint(ctx, r.job, func(ctx context.Context) error { return r.Store.saveMaintenance(ctx, *r.m) })
}

// quarantine shows from the moment the machine's power was dealt with, not only once its port is gone.
func (r *machineRun) quarantine(ctx context.Context) error {
	if r.m.LeaseID != "" {
		if err := r.Store.quarantineRental(ctx, r.m.LeaseID, r.ref("quarantine")); err != nil {
			return err
		}
	}
	if r.host != nil {
		// Do not make a stopped host eligible for release as quarantined rental stock.
		return r.Store.maintenanceExec(ctx, `UPDATE metal_hosts SET state='stopped',reason=$2,root_hash='',updated_at=clock_timestamp() WHERE machine_id=$1 AND state IN ('checking','installing')`, r.mc.ID, r.m.Reason)
	}
	return r.Store.quarantineMaintenance(ctx, *r.m)
}

func (m *Maintenance) enter(step string) {
	m.Step, m.Since, m.Waiting = step, time.Now().UTC(), ""
	m.work.Sent, m.work.Mark, m.work.Tries = nil, "", 0
}

func (m *Maintenance) fail(reason string) {
	m.Reason = reason
	switch m.Step {
	case stepHostEnroll, stepHostManage, stepHostInspect:
		m.enter(stepHostStop)
		return
	}
	if strings.HasPrefix(m.Step, adopting) { // a running rental: its power and its wire are left alone
		m.enter(stepAdoptFail)
		return
	}
	if strings.HasPrefix(m.Step, switching) {
		m.enter(stepSwitchFail)
		return
	}
	m.enter(stepFailOff)
}

// ref names what this job did or read back at this moment, for a receipt.
func (r *machineRun) ref(what string) string {
	return fmt.Sprintf("job-%d.%s.%s", r.m.Generation, what, time.Now().UTC().Format("20060102T150405Z"))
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
