package metal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Correction is the identity that a machine really has. RootDisk is needed when the recorded one is not among its disks.
type Correction struct {
	Enrollment
	RootDisk string `json:"root_disk,omitempty"`
}

// lockUnused locks a machine that neither a job nor a customer uses: enrolled and never prepared, or quarantined with its
// port VMs proven gone. l is the rental whose authorized return waits for the machine; without one it is empty.
func (s *Store) lockUnused(ctx context.Context, tx pgx.Tx, id string) (m Machine, l Lease, err error) {
	if err = refuseHost(tx.QueryRow(ctx, isHost, id)); err != nil {
		return m, l, err
	}
	l, err = lease(tx.QueryRow(ctx, leases+` WHERE machine_id=$1 AND `+activeLease, id))
	switch {
	case err == nil:
		var phase DeliveryPhase
		assigned := fmt.Errorf("%w: the machine is still assigned. Return lease %s first", ErrConflict, l.ID)
		if l.Mode != Rental {
			return m, l, assigned
		}
		if l, m, phase, _, err = s.lockRental(ctx, l.ID); err != nil {
			return m, l, err
		}
		if phase != ReturnHeld && phase != Isolated {
			return m, l, assigned
		}
	case errors.Is(err, ErrNotFound):
		if m, err = machine(tx.QueryRow(ctx, machines+` WHERE id=$1 FOR UPDATE`, id)); err != nil {
			return m, Lease{}, err
		}
	default:
		return m, l, err
	}
	if m.StockState == StockEnrolled && m.NodeUUID == "" {
		return m, l, nil
	}
	if m.StockState != StockQuarantined {
		return m, l, fmt.Errorf("%w: the machine is %s. Only a quarantined machine, or one that was never prepared, can be corrected or retired", ErrConflict, m.StockState)
	}
	held, err := scanMaintenance(tx.QueryRow(ctx, maintenances+` WHERE machine_id=$1 AND ended_at IS NULL`, id))
	if errors.Is(err, ErrNotFound) {
		return m, l, nil
	}
	if err == nil && (held.Step != stepQuarantined || held.port) {
		err = fmt.Errorf("%w: the machine is still being isolated", ErrConflict)
	}
	return m, l, err
}

// CorrectIdentity records what an operator found at the machine: a replaced disk, card or mainboard, or a typing error. It
// proves nothing: the next inspection compares the machine with it. before is the record that it replaces.
func (s *Store) CorrectIdentity(ctx context.Context, id string, in Correction) (before, m Machine, err error) {
	in.Identity, err = in.Identity.canonical()
	if err != nil || !validID(id) || !validID(in.QualificationRef) {
		return before, m, ErrInvalid
	}
	if err := s.checkFence(ctx); err != nil {
		return before, m, err
	}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		var l Lease
		if before, l, err = s.lockUnused(ctx, tx, id); err != nil {
			return err
		}
		if before.StockState != StockEnrolled && in.Identity.Site != before.Identity.Site {
			return fmt.Errorf("%w: the site of a prepared machine cannot change. Retire it, then enroll it at the other site", ErrConflict)
		}
		// A return sends power requests before its inspection, so it must keep the system that the last one matched.
		if l.ID != "" && in.Identity.SystemID != before.Identity.SystemID {
			return fmt.Errorf("%w: the system ID cannot change during a return. Retire the machine, then enroll it again", ErrConflict)
		}
		root := cmp.Or(in.RootDisk, before.RootDisk)
		if root != "" && !slices.Contains(in.Identity.DiskSerials, root) {
			return fmt.Errorf("%w: disk %s is not among the disks. Name one of them in root_disk", ErrInvalid, root)
		}
		if _, err := tx.Exec(ctx, `UPDATE metal_machines SET identity=$2,qualification_ref=$3,root_disk=$4 WHERE id=$1`, id, in.Identity, in.QualificationRef, root); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM metal_machine_disks WHERE machine_id=$1`, id); err != nil {
			return err
		}
		if err := s.claimDisks(ctx, tx, id, in.Identity.DiskSerials); err != nil {
			return err
		}
		m = before
		m.Enrollment, m.RootDisk = in.Enrollment, root
		return nil
	})
	if err != nil {
		return Machine{}, Machine{}, writeError(err)
	}
	return before, m, nil
}

// RetireMachine writes a machine off for good. It ends the rental whose return waits for it, without a proof that the disks
// were erased: evidence names what the operator did with them. The serials, the switch port and the wire are free for another
// enrollment. A repeat changes nothing.
func (s *Store) RetireMachine(ctx context.Context, id, evidence, actor string) (m Machine, applied bool, err error) {
	if !validID(id) || !validID(evidence) || actor == "" {
		return m, false, ErrInvalid
	}
	if err := s.checkFence(ctx); err != nil {
		return m, false, err
	}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		var l Lease
		m, l, err = s.lockUnused(ctx, tx, id)
		if m.StockState == StockRetired {
			return nil
		}
		if err != nil {
			return err
		}
		if l.ID != "" {
			if err := guardWorkerReturn(ctx, tx, l.ID); err != nil {
				return err
			}
			if err := s.releaseNetwork(ctx, tx, l); err != nil {
				return err
			}
			e := rentalEvidence(l, m, WriteOff, evidence, nil)
			e.Phase, e.Outcome = DeliveryReturned, "written_off_without_erase"
			if _, err := recordDelivery(ctx, tx, l, Returned, e, actor); err != nil {
				if errors.Is(writeError(err), ErrConflict) {
					return fmt.Errorf("%w: another receipt has the evidence reference %s", ErrConflict, evidence)
				}
				return err
			}
		}
		for _, sql := range []string{
			`UPDATE metal_maintenance SET ended_at=clock_timestamp() WHERE machine_id=$1 AND ended_at IS NULL`,
			`DELETE FROM metal_machine_disks WHERE machine_id=$1`,
			`DELETE FROM metal_gpu_cards WHERE machine_id=$1`,
		} {
			if _, err := tx.Exec(ctx, sql, id); err != nil {
				return err
			}
		}
		m.StockState, m.StockReason = StockRetired, "written off, evidence "+evidence
		_, err = tx.Exec(ctx, `UPDATE metal_machines SET stock_state=$2,stock_reason=$3,bmc_address='',bmc_username='',bmc_secret='' WHERE id=$1`, id, m.StockState, m.StockReason)
		applied = err == nil
		return err
	})
	if err != nil {
		return Machine{}, false, err
	}
	return m, applied, nil
}
