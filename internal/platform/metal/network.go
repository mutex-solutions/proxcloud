package metal

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const AddressNIC = "metal"

func AddressOwner(leaseID string) string { return "metal:" + leaseID }

var privateIPv4 = [...]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16")}

type NetworkRequest struct {
	ProjectID  string `json:"project_id"`
	Generation int64  `json:"generation"`
	Revision   int64  `json:"revision"`
	ServiceID  string `json:"service_id"`
	VNet       string `json:"vnet"`
	CIDR       string `json:"cidr"`
	IP         string `json:"ip"`
}

func (n NetworkRequest) Validate() error {
	if !validID(n.ProjectID) || !validID(n.ServiceID) || !validID(n.VNet) || n.Generation <= 0 || n.Revision <= 0 {
		return ErrInvalid
	}
	prefix, perr := netip.ParsePrefix(n.CIDR)
	ip, ierr := netip.ParseAddr(n.IP)
	if perr != nil || ierr != nil || prefix != prefix.Masked() || !ip.Is4() || !ip.IsPrivate() || !prefix.Contains(ip) {
		return ErrInvalid
	}
	// The entire subnet, not just this host, must lie in private IPv4 space.
	for _, block := range privateIPv4 {
		if block.Contains(prefix.Addr()) && block.Bits() <= prefix.Bits() && prefix.Bits() <= 30 {
			return nil
		}
	}
	return ErrInvalid
}

type NetworkBinding struct {
	LeaseID string `json:"lease_id"`
	NetworkRequest
	Gateway    string    `json:"gateway"`
	RecordedAt time.Time `json:"recorded_at"`
	RecordedBy string    `json:"recorded_by"`
}

// Network returns a durable receipt, not a live network authorization. The
// record survives retirement, when the exact shared IP allocation is released.
func (s *Store) Network(ctx context.Context, leaseID string) (NetworkBinding, error) {
	return scanBinding(s.db.Pool.QueryRow(ctx, `SELECT binding FROM metal_network_bindings WHERE lease_id=$1`, leaseID))
}

func scanBinding(row pgx.Row) (b NetworkBinding, err error) {
	err = row.Scan(&b)
	return b, rowError(err)
}

func (s *Store) BlockingNetwork(ctx context.Context, serviceID, vnet string) (string, error) {
	return s.networkHold(ctx, `AND b.vnet=$2`, serviceID, vnet)
}

func (s *Store) BlockingProvider(ctx context.Context, serviceID string) (string, error) {
	id, err := s.networkHold(ctx, "", serviceID)
	if err != nil || id != "" {
		return id, err
	}
	return s.held(ctx, `SELECT machine_id FROM metal_maintenance WHERE service_id=$1 AND ended_at IS NULL
AND (port_identity IS NOT NULL OR progress->>'step' <> '`+stepQuarantined+`')
UNION ALL SELECT machine_id FROM metal_hosts WHERE service_id=$1 AND (closed OR state NOT IN ('open','cancelled'))
ORDER BY machine_id LIMIT 1`, serviceID)
}

func (s *Store) networkHold(ctx context.Context, scope string, args ...any) (string, error) {
	return s.held(ctx, `SELECT b.lease_id FROM metal_network_bindings b JOIN metal_leases l ON l.id=b.lease_id
WHERE `+activeLease+` AND b.service_id=$1 `+scope+` ORDER BY b.lease_id LIMIT 1`, args...)
}

func (s *Store) held(ctx context.Context, sql string, args ...any) (string, error) {
	var q interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	} = s.db.Pool
	if pgdoc.RejectInheritedTransaction(ctx) != nil {
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return "", err
		}
		q = tx
	}
	var id string
	err := q.QueryRow(ctx, sql, args...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ErrAddressTaken: another machine got the address in the meantime.
var ErrAddressTaken = fmt.Errorf("%w: the address is taken", ErrConflict)

// BindNetwork commits the checked offline network binding with the same IPAM
// key used by VMs and clusters. The caller holds the portal SDN lock and must
// read the live VNet before arriving here. No remote I/O runs in this tx.
// The order of a rental calls it in the transaction that reserved the machine.
func (s *Store) BindNetwork(ctx context.Context, id string, in NetworkRequest, gateway, actor string, stillCurrent func(context.Context) error) (NetworkBinding, bool, error) {
	if err := in.Validate(); err != nil || !validID(id) || actor == "" || stillCurrent == nil {
		return NetworkBinding{}, false, ErrInvalid
	}
	prefix, _ := netip.ParsePrefix(in.CIDR)
	// Pool() excludes network and broadcast; the customer and gateway must be
	// distinct usable hosts even if a caller hands the store a bad observation.
	subnet := externalservice.PVEPublicNetwork{CIDR: in.CIDR}
	if gateway == in.IP || !subnet.Offers(gateway) || !subnet.Offers(in.IP) {
		return NetworkBinding{}, false, ErrInvalid
	}
	col := s.db.C("pvePublicIp")
	if err := col.Ensure(ctx); err != nil {
		return NetworkBinding{}, false, err
	}
	var out NetworkBinding
	var created bool
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockXact(ctx, externalservice.PVEProvidersLock); err != nil {
			return err
		}
		status, err := s.lockProject(ctx, in.ProjectID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, in.ProjectID))
		if err != nil {
			return err
		}
		out, err = scanBinding(tx.QueryRow(ctx, `SELECT binding FROM metal_network_bindings WHERE lease_id=$1`, id))
		if err == nil {
			if out.NetworkRequest != in {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if status != "ENABLED" || l.State != Reserved || l.Generation != in.Generation || l.Revision != in.Revision {
			return ErrConflict
		}
		if err := stillCurrent(ctx); err != nil {
			return err
		}
		out = NetworkBinding{LeaseID: id, NetworkRequest: in, Gateway: gateway, RecordedAt: time.Now().UTC(), RecordedBy: actor}
		_, err = col.InsertOne(ctx, pgdoc.M{"_id": addressID(out), "serviceId": in.ServiceID, "networkId": in.VNet, "ip": in.IP, "prefix": prefix.Bits(),
			"projectId": in.ProjectID, "serverId": AddressOwner(id), "nic": AddressNIC, "createdAt": out.RecordedAt})
		if pgdoc.IsDup(err) {
			return ErrAddressTaken
		}
		if err != nil {
			return err
		}
		out, err = scanBinding(tx.QueryRow(ctx, `INSERT INTO metal_network_bindings (lease_id, service_id, vnet, binding) VALUES ($1,$2,$3,$4) RETURNING binding`, id, in.ServiceID, in.VNet, out))
		created = err == nil
		return err
	})
	if err != nil {
		return NetworkBinding{}, false, writeError(err)
	}
	return out, created, nil
}

func addressID(b NetworkBinding) string { return b.ServiceID + "/" + b.VNet + "/" + b.IP }

func (s *Store) releaseNetwork(ctx context.Context, tx pgx.Tx, l Lease) error {
	var b NetworkBinding
	var port bool
	if err := portClosed(ctx, tx, l.ID); err != nil {
		return err
	}
	err := tx.QueryRow(ctx, `SELECT binding, port_identity IS NOT NULL OR EXISTS (SELECT FROM metal_ports p WHERE p.lease_id=b.lease_id AND p.seen <> 'deleted')
FROM metal_network_bindings b WHERE lease_id=$1 FOR UPDATE`, l.ID).Scan(&b, &port)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // a ledger-only assignment never held an address
	}
	if err != nil {
		return err
	}
	if port {
		return ErrPortRemains
	}
	if _, err := tx.Exec(ctx, `DELETE FROM metal_ports WHERE lease_id=$1`, l.ID); err != nil {
		return err
	}
	if b.LeaseID != l.ID || b.ProjectID != l.ProjectID || b.Generation != l.Generation {
		return fmt.Errorf("%w: Metal binding identity cannot be confirmed", ErrConflict)
	}
	col := s.db.C("pvePublicIp")
	removed, err := col.DeleteOne(ctx, pgdoc.M{"_id": addressID(b), "serviceId": b.ServiceID, "networkId": b.VNet, "ip": b.IP,
		"projectId": l.ProjectID, "serverId": AddressOwner(l.ID), "nic": AddressNIC})
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("%w: Metal IP ownership cannot be confirmed", ErrConflict)
	}
	return nil
}
