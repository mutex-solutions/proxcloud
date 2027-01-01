package metal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// The power of a delivered rental, by its customer or because its project was suspended. It is work of the machine job,
// so it never runs beside a return, an adoption or another request, and its request is followed to its end.
const (
	switching        = "switch_"
	stepOffSoft      = switching + "off_soft"
	stepOffHard      = switching + "off_hard"
	stepRestartSoft  = switching + "reboot_soft"
	stepRestartHard  = switching + "reboot_hard"
	stepSwitchOn     = switching + "on"
	stepSuspend      = switching + "suspend"
	stepSwitchFail   = "switching_ends"
	stepSwitched     = "switched"
	stepSwitchFailed = "switching_failed"
)

type PowerAction string

const (
	PowerOn     PowerAction = "on"
	PowerOff    PowerAction = "off"
	PowerReboot PowerAction = "reboot"
)

var powerSteps = map[PowerAction]string{PowerOn: stepSwitchOn, PowerOff: stepOffSoft, PowerReboot: stepRestartSoft}

// powerAction is what a step of a power request works on, "" for any other step. A reboot ends as an "on".
func powerAction(step string) PowerAction {
	switch step {
	case stepSwitchOn:
		return PowerOn
	case stepOffSoft, stepOffHard, stepSuspend:
		return PowerOff
	case stepRestartSoft, stepRestartHard:
		return PowerReboot
	}
	return ""
}

// What a suspension did to a rental (metal_ports.suspended). Only a machine that it stopped is started again.
const (
	suspendAsked   = "asked"   // handled; the machine was off already, or nothing was sent
	suspendStopped = "stopped" // the machine was on when it was asked to shut down
)

var (
	ErrNotRunning = fmt.Errorf("%w: only a delivered rental without a fault can be switched", ErrConflict)
	ErrBusy       = fmt.Errorf("%w: other work on the machine is not finished", ErrConflict)
	ErrSuspended  = fmt.Errorf("%w: the project is not enabled", ErrConflict)
)

// Power queues a customer's request. A repeat of what is under way answers that work. A machine that the customer switches
// off stays off, also after a suspension of its project.
func (r *Maintainer) Power(ctx context.Context, leaseID, projectID string, action PowerAction, actor string) (created bool, err error) {
	step := powerSteps[action]
	if step == "" || actor == "" {
		return false, ErrInvalid
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return false, err
	}
	return r.switchPower(ctx, leaseID, actor, func(l Lease, enabled bool, _ string) (string, string, error) {
		switch {
		case l.ProjectID != projectID:
			return "", "", ErrNotFound
		case action != PowerOff && !enabled:
			return "", "", ErrSuspended
		case action != PowerOff && len(r.Disagreements()) > 0:
			return "", "", ErrOnHold
		}
		return step, "", nil
	})
}

// switchPower asks choose for the first step, "" for none, and for the new mark of the suspension, under the locks of the
// lease.
func (r *Maintainer) switchPower(ctx context.Context, leaseID, actor string, choose func(l Lease, enabled bool, suspended string) (step, mark string, err error)) (created bool, err error) {
	s := r.Store
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		l, mc, phase, status, err := s.lockRental(ctx, leaseID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		var suspended string
		if err := tx.QueryRow(ctx, `SELECT suspended FROM metal_ports WHERE lease_id=$1 FOR UPDATE`, l.ID).Scan(&suspended); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		step, mark, err := choose(l, status == "ENABLED", suspended)
		if err != nil {
			return err
		}
		if phase != Delivered || l.State != HandoverVerified || mc.Identity.Site != r.Wiring.Site {
			return ErrNotRunning
		}
		held, err := scanMaintenance(tx.QueryRow(ctx, maintenances+` WHERE machine_id=$1 AND ended_at IS NULL`, mc.ID))
		if err == nil && step != "" && powerAction(held.Step) == powerAction(step) && held.Step != stepSuspend {
			return nil
		}
		if err == nil {
			return ErrBusy
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := s.admit(ctx); err != nil {
			return err
		}
		if err := s.markSuspended(ctx, l.ID, mark); err != nil || step == "" {
			return err
		}
		_, err = s.hold(ctx, tx, r.Jobs, r.Wiring, r.Network, Maintenance{MachineID: mc.ID, LeaseID: l.ID, StartedBy: actor, Progress: Progress{Step: step}})
		created = err == nil
		return err
	})
	return created && err == nil, writeError(err)
}

func (s *Store) markSuspended(ctx context.Context, leaseID, mark string) error {
	return s.maintenanceExec(ctx, `UPDATE metal_ports SET suspended=$2 WHERE lease_id=$1`, leaseID, mark)
}

// sweepRentals asks the machines of suspended projects to shut down, once each, and starts those again whose project is
// enabled. It also ends the charge of a rental that an older version has cut off: SavePort does both in one commit.
func (r *Maintainer) sweepRentals(ctx context.Context) error {
	const from = `SELECT l.id FROM metal_leases l JOIN metal_machines m ON m.id=l.machine_id JOIN metal_deliveries d ON d.lease_id=l.id
JOIN metal_ports p ON p.lease_id=l.id LEFT JOIN project j ON j.id=l.project_id WHERE l.assignment_mode='rental' AND m.identity->>'site'=$1 AND `
	find := func(where string) ([]string, error) {
		rows, err := r.Store.db.Pool.Query(ctx, from+where, r.Wiring.Site)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowTo[string])
	}
	ids, err := find(`l.assignment_state='offline_handover_verified' AND d.phase='delivered'
AND (coalesce(j.doc->>'status','')='ENABLED') = (p.suspended<>'')
AND NOT EXISTS (SELECT 1 FROM metal_maintenance h WHERE h.machine_id=m.id AND h.ended_at IS NULL) LIMIT 100`)
	if err != nil {
		return err
	}
	var failed error
	for _, id := range ids {
		_, err := r.switchPower(ctx, id, systemActor, func(_ Lease, enabled bool, suspended string) (string, string, error) {
			switch {
			case !enabled && suspended == "":
				return stepSuspend, suspendAsked, nil
			case enabled && suspended == suspendStopped:
				return stepSwitchOn, suspended, nil // powerOn takes the mark away
			case enabled:
				return "", "", nil
			}
			return "", suspended, nil
		})
		if err != nil && !errors.Is(err, ErrConflict) {
			failed = errors.Join(failed, err)
		}
	}
	// All of them: a lease stays here after its charge has ended, and would take the place of another in a batch.
	if ids, err = find(`l.assignment_state='quarantined' AND d.phase='quarantined'`); err != nil || r.Rows == nil {
		return errors.Join(failed, err)
	}
	for _, id := range ids {
		failed = errors.Join(failed, r.Store.endCharge(ctx, id, r.Rows))
	}
	return failed
}

// EndCutOffCharge ends the charge of a rental that is in quarantine, at its fault. It does nothing for any other lease and on
// a repeat.
func (s *Store) EndCutOffCharge(ctx context.Context, id string) error {
	l, err := s.Lease(ctx, id)
	if errors.Is(err, ErrNotFound) || err == nil && (l.Mode != Rental || l.State != Quarantined) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.endCharge(ctx, id, CloudRows{Cloud: cloud.NewRepo(s.db)})
}

func (s *Store) endCharge(ctx context.Context, id string, rows RentalRows) error {
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		l, _, phase, _, err := s.lockRental(ctx, id)
		if err != nil || phase != DeliveryHeld { // returned meanwhile: that ended the charge
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		var at time.Time
		if err := tx.QueryRow(ctx, cutOffAt, id).Scan(&at); err != nil {
			return err
		}
		return rows.EndRow(ctx, l, at)
	})
}

// cutOffAt is the start of the quarantine that a lease is in now: it may have come back from an earlier one.
const cutOffAt = `SELECT min(recorded_at) FROM metal_receipts WHERE lease_id=$1 AND state='quarantined'
AND revision > (SELECT max(revision) FROM metal_receipts WHERE lease_id=$1 AND state<>'quarantined')`

// ours lets a request leave only for an engine record that serves this rental.
func ours(run func(*machineRun, context.Context) error) func(*machineRun, context.Context) error {
	return func(r *machineRun, ctx context.Context) error {
		if r.m.work.Sent == nil {
			if _, err := r.installed(ctx); err != nil {
				return err
			}
		}
		return run(r, ctx)
	}
}

func (r *machineRun) mark(ctx context.Context, mark string) error {
	return r.Jobs.Checkpoint(ctx, r.job, func(ctx context.Context) error { return r.Store.markSuspended(ctx, r.l.ID, mark) })
}

// suspend asks the system on the machine to shut down, and no more: its data stay as they are.
// ponytail: the engine reads the power every two minutes, so a machine that its customer shut down from inside within
// that time is started again when the project is enabled. Asking the BMC first would close that.
func (r *machineRun) suspend(ctx context.Context) error {
	if r.m.work.Sent == nil {
		enabled, err := r.Store.projectEnabled(ctx, r.l.ProjectID)
		if err != nil || enabled {
			return err
		}
		n, err := r.installed(ctx)
		if err != nil {
			return err
		}
		if n.Switching {
			return waiting("the engine is busy with the machine")
		}
		if n.Power == "power on" {
			if err := r.mark(ctx, suspendStopped); err != nil {
				return err
			}
		}
	}
	return r.shutDown(ctx)
}

// powerOn starts the machine for an enabled project, once its port was read back open. A machine that is on stays on.
func (r *machineRun) powerOn(ctx context.Context) error {
	if r.m.work.Sent == nil {
		enabled, err := r.Store.projectEnabled(ctx, r.l.ProjectID)
		if err != nil {
			return err
		}
		if !enabled { // it is to run again when the project is enabled
			if err := r.mark(ctx, suspendStopped); err != nil {
				return err
			}
			return refusal("the project is not enabled")
		}
		n, err := r.installed(ctx)
		if err != nil {
			return err
		}
		if n.Switching {
			return waiting("the engine is busy with the machine")
		}
		p, err := r.Store.Port(ctx, r.l.ID)
		if err != nil {
			return err
		}
		if !p.Open() || p.Seen != PortCustomer || !p.Verified {
			return waiting("the port of the rental to open to its network")
		}
		if err := r.mark(ctx, ""); err != nil {
			return err
		}
	}
	return r.switchOn(ctx)
}

// RentalView is what the portal knows of a rental, for its customer's view. Nothing of the hardware or the site is for him.
type RentalView struct {
	Lease
	Order                   RentalSelection
	Phase                   DeliveryPhase
	IP, Gateway, CIDR       string
	Step                    string      // of the newest work on the machine
	Working                 bool        // that work is not finished
	Switching               PowerAction // the power request under way
	PowerFailed             bool        // the last request
	PortClosed              bool        // for a suspended project
	NetworkDown             bool        // see Port
	DeliveredAt, ReturnedAt *time.Time
	node                    string
}

const rentals = `SELECT l.id, l.project_id, l.generation, l.assignment_state, l.created_at, l.rental_order, coalesce(d.phase,''), m.node_uuid,
coalesce(b.binding->>'ip',''), coalesce(b.binding->>'gateway',''), coalesce(b.binding->>'cidr',''), coalesce(h.step,''), h.generation IS NOT NULL AND h.ended_at IS NULL,
coalesce(p.wanted='customer' AND p.seen='closed' AND coalesce(j.doc->>'status','')<>'ENABLED',false), ` + networkDown + `,
(SELECT min(recorded_at) FROM metal_receipts r WHERE r.lease_id=l.id AND r.delivery->>'step'='confirm_delivery'),
(SELECT min(recorded_at) FROM metal_receipts r WHERE r.lease_id=l.id AND r.delivery->>'step'='request_return')
FROM metal_leases l JOIN metal_machines m ON m.id=l.machine_id LEFT JOIN metal_deliveries d ON d.lease_id=l.id
LEFT JOIN metal_network_bindings b ON b.lease_id=l.id LEFT JOIN metal_ports p ON p.lease_id=l.id LEFT JOIN project j ON j.id=l.project_id
LEFT JOIN LATERAL (SELECT generation, ended_at, progress->>'step' AS step FROM metal_maintenance w WHERE w.lease_id=l.id ORDER BY generation DESC LIMIT 1) h ON true
WHERE l.assignment_mode='rental' AND l.project_id=$1 AND `

func scanRental(row row) (x RentalView, err error) {
	err = row.Scan(&x.ID, &x.ProjectID, &x.Generation, &x.State, &x.CreatedAt, &x.Order, &x.Phase, &x.node, &x.IP, &x.Gateway, &x.CIDR,
		&x.Step, &x.Working, &x.PortClosed, &x.NetworkDown, &x.DeliveredAt, &x.ReturnedAt)
	if x.Working {
		x.Switching = powerAction(x.Step)
	}
	x.PowerFailed = x.Step == stepSwitchFailed
	return x, rowError(err)
}

// Rentals lists what a project rents now, newest first.
func (s *Store) Rentals(ctx context.Context, projectID string) ([]RentalView, error) {
	rows, err := s.db.Pool.Query(ctx, rentals+activeLease+` ORDER BY l.created_at DESC, l.id`, projectID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (RentalView, error) { return scanRental(row) })
}

// Rental reads one of a project, also after its return.
func (s *Store) Rental(ctx context.Context, projectID, id string) (RentalView, error) {
	return scanRental(s.db.Pool.QueryRow(ctx, rentals+`l.id=$2`, projectID, id))
}

// RentalByRequest finds the order that a repeat repeats.
func (s *Store) RentalByRequest(ctx context.Context, projectID, requestID string) (RentalView, error) {
	return scanRental(s.db.Pool.QueryRow(ctx, rentals+`l.request_id=$2`, projectID, requestID))
}

// PowerStates asks the engine for the last power state it read of delivered rentals: on, off, or absent when it is not known.
func (r *Maintainer) PowerStates(ctx context.Context, list ...RentalView) (map[string]PowerAction, error) {
	out := map[string]PowerAction{}
	var nodes map[string]string
	for _, x := range list {
		if x.Phase != Delivered {
			continue
		}
		if nodes == nil {
			records, err := r.Engine.Assignments(ctx)
			if err != nil {
				return nil, err
			}
			nodes = map[string]string{}
			for id, n := range records {
				nodes[id+"/"+n.Instance] = strings.TrimPrefix(n.Power, "power ")
			}
		}
		if p := PowerAction(nodes[x.node+"/"+DeliveryInstance(x.ID, x.Generation)]); p == PowerOn || p == PowerOff {
			out[x.ID] = p
		}
	}
	return out, nil
}
