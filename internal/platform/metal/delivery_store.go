package metal

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
)

// Called under the lease lock, including when routes are switched off. Once
// adopted, no Stage A transition may bypass the stricter return proof chain.
func beforeDelivery(ctx context.Context, tx pgx.Tx, id string) error {
	var managed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM metal_deliveries WHERE lease_id=$1)`, id).Scan(&managed); err != nil {
		return err
	}
	if managed {
		return ErrConflict
	}
	return nil
}

func (s *Store) deliveryCheckpoint(ctx context.Context, id string, e DeliveryEvidence, actor, outcome string) (Receipt, bool, error) {
	var out Receipt
	var applied bool
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		status, err := s.lockProject(ctx, e.ProjectID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, e.ProjectID))
		if err != nil {
			return err
		}
		m, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1`, l.MachineID))
		if err != nil {
			return err
		}
		if l.Mode != Dedicated || l.MachineID != e.MachineID || l.Generation != e.Generation || m.Identity.Site != e.Site ||
			(m.NodeUUID != "" && m.NodeUUID != e.NodeUUID) {
			return ErrConflict
		}
		if e.Revision < l.Revision {
			out, err = receipt(tx.QueryRow(ctx, receipts+` WHERE lease_id=$1 AND revision=$2`, id, e.Revision+1))
			if errors.Is(err, ErrNotFound) || err == nil && !sameDelivery(out, e) {
				return ErrConflict
			}
			return err
		}
		if l.Revision != e.Revision || l.State == Retired || (e.Step == PrepareHandoff || e.Step == ConfirmDelivery) && status != "ENABLED" {
			return ErrConflict
		}
		// The authorized return is recorded, and ends the charge, also while a worker still has to be detached. The
		// machine, its address and the worker's hold stay until then.
		if e.Step == ConfirmIsolation || e.Step == RetireDelivery {
			if err := guardWorkerReturn(ctx, tx, id); err != nil {
				return err
			}
		}
		if e.Step == RequestReturn {
			if err := guardActiveWorker(ctx, tx, id); err != nil {
				return err
			}
		}
		var site, node, instance string
		var phase DeliveryPhase
		err = tx.QueryRow(ctx, `SELECT site,node_uuid,instance_uuid,phase FROM metal_deliveries WHERE lease_id=$1`, id).Scan(&site, &node, &instance, &phase)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && (site != e.Site || node != e.NodeUUID || instance != e.InstanceUUID) {
			return ErrConflict
		}
		if phase == "" {
			// Read only a UUID previously matched to this lease by Stage A's
			// site-bound observer. Operator input alone cannot select a new target.
			r, err := receipt(tx.QueryRow(ctx, receipts+` WHERE lease_id=$1 AND action=$2 ORDER BY revision DESC LIMIT 1`, id, ReconcileIronic))
			if err != nil {
				return err
			}
			if !managedNode(r, e) {
				return ErrConflict
			}
		}
		next, err := nextDelivery(phase, l.State, e.Step)
		if err != nil {
			return err
		}
		// A drift report may describe missing IPAM or uncertain wiring. Freeze
		// even then: it never releases a worker, address, wire or assignment.
		if e.Step != RequestReturn && e.Step != ReportDrift {
			if e.Proof == nil || !m.Identity.equal(e.Proof.Identity) {
				return ErrConflict
			}
			if err := s.checkAddress(ctx, tx, l, e); err != nil {
				return err
			}
		}
		if outcome == "" {
			return nil
		} // read Ironic with no transaction held
		next, state := deliveryResult(phase, next, l.State, e.Step, outcome)
		if state == Retired {
			if err := s.retireDedicated(ctx, tx, l); err != nil {
				return err
			}
		}
		if phase == "" {
			if _, err := tx.Exec(ctx, `UPDATE metal_machines SET node_uuid=$2 WHERE id=$1`, m.ID, e.NodeUUID); err != nil {
				return err
			}
		}
		e.Phase, e.Outcome = next, outcome
		out, err = recordDelivery(ctx, tx, l, state, e, actor)
		applied = err == nil
		return err
	})
	if err != nil {
		return Receipt{}, false, writeError(err)
	}
	return out, applied, nil
}

// checkAddress says that the lease still holds the address of its binding, and that a delivery names that one. Every
// other proof says that the machine reaches nothing, so a port of the lease must be confirmed closed.
func (s *Store) checkAddress(ctx context.Context, tx pgx.Tx, l Lease, e DeliveryEvidence) error {
	b, err := scanBinding(tx.QueryRow(ctx, `SELECT binding FROM metal_network_bindings WHERE lease_id=$1`, l.ID))
	if errors.Is(err, ErrNotFound) && l.Mode == Rental && e.Step == ConfirmIsolation {
		return nil // cancelled before it had an address: there was never a customer port
	}
	if err != nil {
		return err
	}
	if b.LeaseID != l.ID || b.ProjectID != l.ProjectID || b.Generation != l.Generation || b.NetworkRequest.Validate() != nil || e.Step == ConfirmDelivery && (e.Proof.IP != b.IP || e.Proof.Gateway != b.Gateway) {
		return ErrConflict
	}
	var address struct {
		ProjectID string `json:"projectId"`
		Owner     string `json:"serverId"`
		IP        string `json:"ip"`
		NIC       string `json:"nic"`
		ServiceID string `json:"serviceId"`
		VNet      string `json:"networkId"`
	}
	found, err := s.db.C("pvePublicIp").GetForUpdate(ctx, addressID(b), &address)
	if err != nil {
		return err
	}
	if !found || address.ProjectID != l.ProjectID || address.Owner != AddressOwner(l.ID) || address.NIC != AddressNIC || address.IP != b.IP || address.ServiceID != b.ServiceID || address.VNet != b.VNet {
		return ErrConflict
	}
	if e.Step == ConfirmDelivery {
		return nil
	}
	return portClosed(ctx, tx, l.ID)
}

// recordDelivery writes phase, receipt and lease state together, and with a state that ends the customer's use the wish
// to close the port. e holds the new phase and the outcome.
func recordDelivery(ctx context.Context, tx pgx.Tx, l Lease, state State, e DeliveryEvidence, actor string) (Receipt, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO metal_deliveries (lease_id,site,node_uuid,instance_uuid,phase) VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (lease_id) DO UPDATE SET phase=EXCLUDED.phase`, l.ID, e.Site, e.NodeUUID, e.InstanceUUID, e.Phase); err != nil {
		return Receipt{}, err
	}
	out, err := receipt(tx.QueryRow(ctx, `INSERT INTO metal_receipts (lease_id,revision,state,action,evidence_ref,delivery,recorded_at,recorded_by) VALUES ($1,$2,$3,'delivery_step',$4,$5,$6,$7) RETURNING `+receiptColumns, l.ID, l.Revision+1, state, e.EvidenceRef, e, time.Now().UTC(), actor))
	if err != nil {
		return Receipt{}, err
	}
	return out, saveLease(ctx, tx, l.ID, state, out.Revision)
}

func rentalEvidence(l Lease, m Machine, step DeliveryStep, ref string, proof *DeliveryProof) DeliveryEvidence {
	if proof != nil {
		proof.Identity = m.Identity
	}
	return DeliveryEvidence{Site: m.Identity.Site, InstanceUUID: DeliveryInstance(l.ID, l.Generation), DeliveryRequest: DeliveryRequest{Step: step, Proof: proof,
		IronicRequest: IronicRequest{ProjectID: l.ProjectID, MachineID: l.MachineID, Generation: l.Generation, Revision: l.Revision, NodeUUID: m.NodeUUID, EvidenceRef: ref}}}
}

// lockRental locks project, lease and machine in the order of every other writer.
func (s *Store) lockRental(ctx context.Context, id string) (l Lease, m Machine, phase DeliveryPhase, status string, err error) {
	tx, err := s.db.Tx(ctx)
	if err != nil {
		return
	}
	if l, err = lease(tx.QueryRow(ctx, leases+` WHERE id=$1`, id)); err != nil {
		return
	}
	if status, err = s.lockProject(ctx, l.ProjectID); err != nil {
		return
	}
	if l, err = lease(tx.QueryRow(ctx, leases+` WHERE id=$1 FOR UPDATE`, id)); err != nil {
		return
	}
	if l.Mode != Rental {
		err = fmt.Errorf("%w: the lease is not a rental", ErrConflict)
		return
	}
	if m, err = machine(tx.QueryRow(ctx, machines+` WHERE id=$1 FOR UPDATE`, l.MachineID)); err != nil {
		return
	}
	phase, err = deliveryPhase(ctx, tx, id)
	return
}

// rentalStep is the checkpoint of a rental. It joins the transaction in ctx: the machine job writes it together with its
// own step. The node is the one saved with the machine, never one that a caller names. An operator's evidence cannot
// take this path, and the job cannot take the operator's.
func (s *Store) rentalStep(ctx context.Context, id string, step DeliveryStep, outcome, ref string, proof *DeliveryProof, actor string) (Receipt, error) {
	l, m, phase, status, err := s.lockRental(ctx, id)
	if err != nil {
		return Receipt{}, err
	}
	if (step == PrepareHandoff || step == ConfirmDelivery || step == RestoreDelivery) && status != "ENABLED" {
		return Receipt{}, fmt.Errorf("%w: the project is not enabled", ErrConflict)
	}
	next, err := nextRental(phase, l.State, step)
	if err != nil {
		return Receipt{}, err
	}
	tx, err := s.db.Tx(ctx)
	if err != nil {
		return Receipt{}, err
	}
	e := rentalEvidence(l, m, step, ref, proof)
	if proof != nil {
		if err := s.checkAddress(ctx, tx, l, e); err != nil {
			return Receipt{}, err
		}
	}
	next, state := deliveryResult(phase, next, l.State, step, outcome)
	if step == PrepareHandoff || step == RestoreDelivery {
		state = HandoverVerified
	}
	e.Phase, e.Outcome = next, outcome
	r, err := recordDelivery(ctx, tx, l, state, e, actor)
	return r, writeError(err)
}

// CheckRental says that the lease waits for the first boot of its finished installation, for an enabled project. Ask
// before its port opens to the project's network.
func (s *Store) CheckRental(ctx context.Context, b NetworkBinding) error {
	var ok bool
	err := s.db.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_leases l JOIN metal_deliveries d ON d.lease_id=l.id JOIN "project" p ON p.id=l.project_id
WHERE l.id=$1 AND l.project_id=$2 AND l.generation=$3 AND l.assignment_mode='rental' AND l.assignment_state=$4 AND d.phase=$5 AND p.doc->>'status'='ENABLED')`,
		b.LeaseID, b.ProjectID, b.Generation, HandoverVerified, AwaitingBoot).Scan(&ok)
	if err == nil && !ok {
		return fmt.Errorf("%w: the rental is not waiting for its first boot", ErrConflict)
	}
	return err
}

func sameDelivery(r Receipt, e DeliveryEvidence) bool {
	return r.Action == "delivery_step" && r.EvidenceRef == e.EvidenceRef && r.Delivery != nil && r.Delivery.Site == e.Site && r.Delivery.InstanceUUID == e.InstanceUUID && reflect.DeepEqual(r.Delivery.DeliveryRequest, e.DeliveryRequest)
}

func managedNode(r Receipt, e DeliveryEvidence) bool {
	i := r.Ironic
	return r.Action == ReconcileIronic && i != nil && i.Outcome == "engine_record_only" && i.ProjectID == e.ProjectID && i.MachineID == e.MachineID && i.Generation == e.Generation && i.NodeUUID == e.NodeUUID && i.Site == e.Site
}
