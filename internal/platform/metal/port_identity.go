package metal

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

var _ pve.MetalPortJournal = (*Store)(nil)

// PortIdentity returns nil only for an existing binding without a port.
func (s *Store) PortIdentity(ctx context.Context, leaseID string) (*pve.MetalPortIdentity, error) {
	var id *pve.MetalPortIdentity
	err := s.db.Pool.QueryRow(ctx, `SELECT b.port_identity FROM metal_network_bindings b JOIN metal_leases l ON l.id=b.lease_id
WHERE b.lease_id=$1 AND l.assignment_state NOT IN ('retired','returned') AND l.generation::text=b.binding->>'generation'`, leaseID).Scan(&id)
	return id, rowError(err)
}

// SavePortIdentity must commit independently before the controller can boot
// the clone. Never replace a previous assignment, even on an exact retry.
func (s *Store) SavePortIdentity(ctx context.Context, id pve.MetalPortIdentity) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if !recordablePort(id) {
		return ErrInvalid
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		status, err := s.lockProject(ctx, id.ProjectID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 FOR UPDATE`, id.LeaseID))
		if err != nil {
			return err
		}
		if status != "ENABLED" || l.State != HandoverVerified || l.Generation != id.Generation || l.ProjectID != id.ProjectID {
			return ErrConflict
		}
		if l.Mode != Dedicated {
			return ErrConflict
		}
		m, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1`, l.MachineID))
		if err != nil {
			return err
		}
		if m.Identity.ProxmoxNode != id.Node || m.Identity.DataMAC != id.MAC || m.Identity.WireVLAN != id.WireVLAN {
			return ErrConflict
		}
		tag, err := tx.Exec(ctx, `UPDATE metal_network_bindings SET port_identity=$2
WHERE lease_id=$1 AND port_identity IS NULL AND service_id=$3 AND vnet=$4
AND binding->>'ip'=$5 AND binding->>'gateway'=$6 AND binding->>'cidr'=$7`, l.ID, id, id.ServiceID, id.VNet, id.IP, id.Gateway, id.CIDR)
		if err != nil {
			return writeError(err)
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		return nil
	})
}

func recordablePort(id pve.MetalPortIdentity) bool {
	return id.Pool == pve.MetalPortPool && id.VMID >= 100 && id.ClusterCA != "" && id.UUID != "" && id.Stamp != "" && id.Disks["scsi0"] != ""
}

// ForgetPortIdentity is called only after the destroy task and VMID readback.
func (s *Store) ForgetPortIdentity(ctx context.Context, id pve.MetalPortIdentity) error {
	tag, err := s.db.Pool.Exec(ctx, `UPDATE metal_network_bindings SET port_identity=NULL WHERE lease_id=$1 AND port_identity=$2`, id.LeaseID, id)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return err
}
