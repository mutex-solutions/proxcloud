package metal

import (
	"context"
	"errors"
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
		if e.Step == RequestReturn || e.Step == ConfirmIsolation || e.Step == RetireDelivery {
			if err := guardWorkerReturn(ctx, tx, id); err != nil {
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
			b, err := scanBinding(tx.QueryRow(ctx, `SELECT binding FROM metal_network_bindings WHERE lease_id=$1`, id))
			if err != nil {
				return err
			}
			if b.LeaseID != id || b.ProjectID != l.ProjectID || b.Generation != l.Generation || b.NetworkRequest.Validate() != nil || e.Step == ConfirmDelivery && (e.Proof.IP != b.IP || e.Proof.Gateway != b.Gateway) {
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
			if !found || address.ProjectID != l.ProjectID || address.Owner != AddressOwner(id) || address.NIC != AddressNIC || address.IP != b.IP || address.ServiceID != b.ServiceID || address.VNet != b.VNet {
				return ErrConflict
			}
			if e.Step != ConfirmDelivery { // every other proof says that the machine reaches nothing
				if err := portClosed(ctx, tx, id); err != nil {
					return err
				}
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
		e.Phase, e.Outcome = next, outcome
		if phase == "" {
			if _, err := tx.Exec(ctx, `UPDATE metal_machines SET node_uuid=$2 WHERE id=$1`, m.ID, e.NodeUUID); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO metal_deliveries (lease_id,site,node_uuid,instance_uuid,phase) VALUES ($1,$2,$3,$4,$5)`, id, e.Site, e.NodeUUID, e.InstanceUUID, next)
		} else {
			_, err = tx.Exec(ctx, `UPDATE metal_deliveries SET phase=$2 WHERE lease_id=$1`, id, next)
		}
		if err != nil {
			return err
		}
		out, err = receipt(tx.QueryRow(ctx, `INSERT INTO metal_receipts (lease_id,revision,state,action,evidence_ref,delivery,recorded_at,recorded_by) VALUES ($1,$2,$3,'delivery_step',$4,$5,$6,$7) RETURNING `+receiptColumns, id, l.Revision+1, state, e.EvidenceRef, e, time.Now().UTC(), actor))
		if err != nil {
			return err
		}
		err = saveLease(ctx, tx, id, state, out.Revision)
		applied = err == nil
		return err
	})
	if err != nil {
		return Receipt{}, false, writeError(err)
	}
	return out, applied, nil
}

func sameDelivery(r Receipt, e DeliveryEvidence) bool {
	return r.Action == "delivery_step" && r.EvidenceRef == e.EvidenceRef && r.Delivery != nil && r.Delivery.Site == e.Site && r.Delivery.InstanceUUID == e.InstanceUUID && reflect.DeepEqual(r.Delivery.DeliveryRequest, e.DeliveryRequest)
}

func managedNode(r Receipt, e DeliveryEvidence) bool {
	i := r.Ironic
	return r.Action == ReconcileIronic && i != nil && i.Outcome == "engine_record_only" && i.ProjectID == e.ProjectID && i.MachineID == e.MachineID && i.Generation == e.Generation && i.NodeUUID == e.NodeUUID && i.Site == e.Site
}
