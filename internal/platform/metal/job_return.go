package metal

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// From an authorized return, or a cancelled installation, back to stock. After these steps come those of a preparation,
// from its first one: they find the machine again, erase every disk and find the disks again.
const (
	stepReturnClose    = "return_close"
	stepReturnShutDown = "return_shut_down"
	stepReturnOff      = "return_power_off"
	stepReturnIsolate  = "return_isolate"
	stepReturnEject    = "return_eject"
	stepReturnUndeploy = "return_undeploy"
)

// Return records the authorized return of a rental, delivered or not, and ends its charge at that moment, or at the port
// fault that had cut it off before. Nothing can refuse it but a wrong lease: a worker that must be detached first, a
// quarantine or a full address range only delay the job. evidence is the operator's reference, "" for the customer's own
// return. A repeat answers the first record.
func (r *Maintainer) Return(ctx context.Context, leaseID, projectID, evidence, actor string) (out Receipt, created bool, err error) {
	if evidence == "" {
		evidence = "return." + leaseID
	}
	if !validID(leaseID) || !validID(projectID) || !validID(evidence) || actor == "" {
		return out, false, ErrInvalid
	}
	if r.Rows == nil {
		return out, false, errors.New("Metal rentals have no billing rows")
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return out, false, err
	}
	s := r.Store
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		l, _, phase, _, err := s.lockRental(ctx, leaseID)
		if err != nil {
			return err
		}
		if l.ProjectID != projectID {
			return ErrNotFound
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		if phase == ReturnHeld || phase == Isolated || phase == DeliveryReturned {
			out, err = receipt(tx.QueryRow(ctx, receipts+` WHERE lease_id=$1 AND delivery->>'step'=$2 ORDER BY revision LIMIT 1`, leaseID, RequestReturn))
			return err
		}
		var cutOff *time.Time // an older version may have left the charge to the sweep
		if phase == DeliveryHeld {
			if err := tx.QueryRow(ctx, cutOffAt, leaseID).Scan(&cutOff); err != nil {
				return err
			}
		}
		if out, err = s.rentalStep(ctx, leaseID, RequestReturn, "return_authorized", evidence, nil, actor); err != nil {
			return err
		}
		end := out.RecordedAt
		if cutOff != nil {
			end = *cutOff
		}
		if err := r.Rows.EndRow(ctx, l, end); err != nil {
			return err
		}
		// A quarantined machine waits for the operator's release.
		_, err = tx.Exec(ctx, `UPDATE metal_machines SET stock_state='cleaning' WHERE id=$1 AND stock_state='leased'`, l.MachineID)
		created = err == nil
		return err
	})
	if err != nil {
		return Receipt{}, false, writeError(err)
	}
	if _, _, err := r.takeBack(ctx, leaseID, "", actor); err != nil && !errors.Is(err, ErrConflict) {
		r.Log.Warn("metal return is recorded, its job starts later", "lease", leaseID, "err", err)
	}
	return out, created, nil
}

// Restore takes a delivered rental that a port fault has quarantined back to its customer: same machine, disks and
// address. The engine must still show this installation. The port VM is made anew, and the port controller opens it after
// the checks of an attach. The time in quarantine is not charged. A repeat answers the first record, until
// the next fault: that one needs a new reference.
func (r *Maintainer) Restore(ctx context.Context, leaseID, projectID, evidence, actor string) (out Receipt, created bool, err error) {
	if !validID(leaseID) || !validID(projectID) || !validID(evidence) || actor == "" {
		return out, false, ErrInvalid
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return out, false, err
	}
	s := r.Store
	var l Lease
	var mc Machine
	// check finds the record of a repeat, or refuses what cannot be restored. It keeps the locks of the lease.
	check := func(ctx context.Context) error {
		var phase DeliveryPhase
		var status string
		var err error
		if l, mc, phase, status, err = s.lockRental(ctx, leaseID); err != nil {
			return err
		}
		if l.ProjectID != projectID {
			return ErrNotFound
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		out, err = receipt(tx.QueryRow(ctx, receipts+` WHERE lease_id=$1 AND evidence_ref=$2 AND delivery->>'step'=$3
AND revision > (SELECT max(revision) FROM metal_receipts WHERE lease_id=$1 AND state='quarantined')`, leaseID, evidence, RestoreDelivery))
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		var delivered, busy, used bool // only a delivery makes a row of the port controller
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_ports WHERE lease_id=$1),EXISTS(SELECT 1 FROM metal_maintenance WHERE machine_id=$2 AND ended_at IS NULL),
EXISTS(SELECT 1 FROM metal_receipts WHERE evidence_ref=$3)`, leaseID, mc.ID, evidence).Scan(&delivered, &busy, &used); err != nil {
			return err
		}
		switch {
		case phase != DeliveryHeld || l.State != Quarantined || mc.StockState != StockLeased || mc.Identity.Site != r.Wiring.Site || !delivered:
			return fmt.Errorf("%w: only a delivered rental that a port fault has quarantined can be restored", ErrConflict)
		case used:
			return fmt.Errorf("%w: the reference %s is already in a receipt. Send a new one for this fault", ErrConflict, evidence)
		case status != "ENABLED":
			return ErrSuspended
		case busy:
			return ErrBusy
		}
		return nil
	}
	if err := s.db.WithTx(ctx, check); err != nil || out.Revision != 0 {
		return out, false, err
	}
	run := &machineRun{Maintainer: r, m: &Maintenance{MachineID: mc.ID, LeaseID: l.ID}, mc: mc, l: l}
	if _, err := run.installed(ctx); err != nil {
		var no refusal
		if errors.As(err, &no) {
			err = fmt.Errorf("%w: %s", ErrConflict, no)
		}
		return out, false, err
	}
	if err := r.Renew(ctx, leaseID); err != nil {
		return out, false, err
	}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := check(ctx); err != nil || out.Revision != 0 {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		b, err := scanBinding(tx.QueryRow(ctx, `SELECT binding FROM metal_network_bindings WHERE lease_id=$1`, leaseID))
		if err != nil {
			return err
		}
		var at time.Time
		if err := tx.QueryRow(ctx, cutOffAt, leaseID).Scan(&at); err != nil {
			return err
		}
		if err := r.Rows.EndRow(ctx, l, at); err != nil { // the sweep may not have come to it yet
			return err
		}
		// The proof makes the checkpoint look at the held address and the closed port.
		if out, err = s.rentalStep(ctx, leaseID, RestoreDelivery, "verified", evidence, &DeliveryProof{IP: b.IP, Gateway: b.Gateway}, actor); err != nil {
			return err
		}
		if err := s.maintenanceExec(ctx, `UPDATE metal_ports SET wanted='customer',seen='closed',fault='',check_error='',checked_at=NULL WHERE lease_id=$1 AND seen='deleted'`, leaseID); err != nil {
			return err
		}
		created = true
		return r.Rows.ResumeRow(ctx, l, mc, b, out.RecordedAt)
	})
	if err != nil {
		return Receipt{}, false, writeError(err)
	}
	return out, created, nil
}

// takeBack queues the job of an authorized return. evidence is an operator's release from quarantine.
func (r *Maintainer) takeBack(ctx context.Context, leaseID, evidence, actor string) (m Maintenance, created bool, err error) {
	if evidence != "" && !validID(evidence) || actor == "" {
		return m, false, ErrInvalid
	}
	s := r.Store
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		l, mc, phase, _, err := s.lockRental(ctx, leaseID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		if phase != ReturnHeld && phase != Isolated {
			return fmt.Errorf("%w: the machine is still assigned. Return lease %s first", ErrConflict, l.ID)
		}
		held, err := scanMaintenance(tx.QueryRow(ctx, maintenances+` WHERE machine_id=$1 AND ended_at IS NULL`, mc.ID))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		busy := err == nil
		switch {
		case busy && mc.StockState == StockCleaning && held.LeaseID == l.ID && held.EvidenceRef == evidence:
			m = held
			return nil
		case evidence == "" && (busy || mc.StockState != StockCleaning):
			return fmt.Errorf("%w: other work on the machine is not finished", ErrConflict)
		case evidence != "" && (mc.StockState != StockQuarantined || busy && (held.Step != stepQuarantined || held.port)):
			return fmt.Errorf("%w: the machine is not quarantined, or is still being isolated", ErrConflict)
		}
		if err := guardWorkerReturn(ctx, tx, l.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE metal_machines SET stock_state='cleaning',stock_reason='' WHERE id=$1`, mc.ID); err != nil {
			return err
		}
		m, err = s.hold(ctx, tx, r.Jobs, r.Wiring, r.Network, Maintenance{MachineID: mc.ID, LeaseID: l.ID, EvidenceRef: evidence, StartedBy: actor, Progress: Progress{Step: stepReturnClose}})
		created = err == nil
		return err
	})
	if err != nil {
		return Maintenance{}, false, writeError(err)
	}
	return m, created, nil
}

// sweepReturns queues the returns that could not start when they were authorized.
func (r *Maintainer) sweepReturns(ctx context.Context) error {
	rows, err := r.Store.db.Pool.Query(ctx, `SELECT l.id FROM metal_leases l JOIN metal_machines m ON m.id=l.machine_id
WHERE l.assignment_mode='rental' AND l.assignment_state='returning' AND m.stock_state='cleaning' AND m.identity->>'site'=$1
AND NOT EXISTS (SELECT 1 FROM metal_maintenance h WHERE h.machine_id=m.id AND h.ended_at IS NULL) LIMIT 100`, r.Wiring.Site)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var failed error
	for _, id := range ids {
		if _, _, err := r.takeBack(ctx, id, "", systemActor); err != nil && !errors.Is(err, ErrConflict) {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// quarantineRental keeps every hold of the lease. An authorized return stays authorized.
func (s *Store) quarantineRental(ctx context.Context, id, ref string) error {
	l, _, _, _, err := s.lockRental(ctx, id)
	if err != nil || l.State == Quarantined {
		return err
	}
	_, err = s.rentalStep(ctx, id, ReportDrift, "job_quarantined", ref, nil, systemActor)
	return err
}

// forgotten says that the engine lost its record of the machine and that an operator knows: the release from quarantine
// is the word that the machine is off. The preparation makes a new record.
func (r *machineRun) forgotten(ctx context.Context) (bool, error) {
	if r.m.EvidenceRef == "" {
		return false, nil
	}
	_, err := r.Engine.Record(ctx, r.mc.NodeUUID)
	if errors.Is(err, ironic.ErrNoRecord) {
		return true, nil
	}
	return false, err
}

// closeCustomer closes the port VM of the lease. A rental without an address never had one: it answers nil.
func (r *machineRun) closeCustomer(ctx context.Context) (CustomerPort, error) {
	if _, err := r.Store.Network(ctx, r.l.ID); errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	p, _, err := r.customer(ctx)
	if err != nil {
		return nil, err
	}
	return p, p.SetStage(ctx, pve.PortClosed)
}

// close cuts the machine off, first of all.
func (r *machineRun) close(ctx context.Context) error {
	if _, err := r.closeCustomer(ctx); err != nil {
		return err
	}
	if !r.m.work.Port {
		return nil
	}
	service, err := r.port(ctx)
	if err != nil {
		return err
	}
	return service.SetStage(ctx, pve.PortClosed)
}

// shutDown gives the system on the machine a minute. Whatever comes of it, a hard power-off follows.
func (r *machineRun) shutDown(ctx context.Context) error {
	if gone, err := r.forgotten(ctx); gone || err != nil {
		return err
	}
	n, err := r.record(ctx)
	if err != nil {
		return err
	}
	if n.Switching {
		return waiting("the system on the machine to shut down")
	}
	if r.m.work.Sent != nil || n.Power != "power on" {
		return nil
	}
	if err := r.ask(ctx, ""); err != nil {
		return err
	}
	if err := r.Engine.SoftPowerOff(ctx, n.UUID); err != nil {
		if errors.Is(err, ironic.ErrRefused) {
			return nil
		}
		return err
	}
	return waiting("the system on the machine to shut down")
}

func (r *machineRun) returnOff(ctx context.Context) error {
	if gone, err := r.forgotten(ctx); gone || err != nil {
		if gone {
			r.m.work.OffRef = r.m.EvidenceRef
		}
		return err
	}
	return r.off(ctx)
}

// isolate deletes every port VM the machine may have, once it is closed. Its addresses stay held.
func (r *machineRun) isolate(ctx context.Context) error {
	if r.m.LeaseID != "" {
		p, err := r.closeCustomer(ctx)
		if err != nil {
			return err
		}
		r.m.work.WireRef = r.ref("no_customer_port")
		if p != nil {
			if err := p.Delete(ctx); err != nil {
				return err
			}
			r.m.work.WireRef = r.ref("customer_port_deleted")
		}
	}
	if !r.m.work.Port {
		return nil
	}
	return r.disconnect(ctx)
}

func (r *machineRun) isolated(ctx context.Context) error {
	w := r.m.work
	_, err := r.Store.rentalStep(ctx, r.l.ID, ConfirmIsolation, "verified", r.ref("isolated"), &DeliveryProof{PowerOffRef: w.OffRef, IsolationRef: w.WireRef, WirePolicyRef: w.WireRef}, systemActor)
	return err
}

func (r *machineRun) returnEject(ctx context.Context) error {
	if gone, err := r.forgotten(ctx); gone || err != nil {
		return err
	}
	return r.eject(ctx)
}

// undeploy ends the installation at the engine, wherever it stopped. It proves nothing about the disks.
func (r *machineRun) undeploy(ctx context.Context) error {
	if gone, err := r.forgotten(ctx); gone || err != nil {
		return err
	}
	n, err := r.record(ctx)
	if err != nil {
		return err
	}
	const what = waiting("the engine to end the installation")
	request := r.Engine.Undeploy
	switch n.Provision {
	case "deploying", "deleting", "adopting":
		return what
	case "active", "deploy failed", "wait call-back", "error":
	case "adopt failed":
		request = r.Engine.Manage
	default:
		if n.Instance == "" {
			return nil
		}
		request = r.Engine.Unassign // reserved, never installed
	}
	if n.Switching { // a node that waits for its agent keeps a target, and may be asked to stop
		return what
	}
	if err := r.again(ctx, 3, "the engine cannot end the installation. Its node history has the cause"); err != nil {
		return err
	}
	if err := request(ctx, n.UUID); err != nil {
		return err
	}
	return what
}
