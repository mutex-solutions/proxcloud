package metal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const hostSchema = `
CREATE TABLE IF NOT EXISTS metal_hosts (
  machine_id text PRIMARY KEY REFERENCES metal_machines(id), service_id text NOT NULL, node text NOT NULL,
  address text NOT NULL, state text NOT NULL, closed boolean NOT NULL DEFAULT false, reason text NOT NULL DEFAULT '',
  found jsonb, approval jsonb, root_hash text NOT NULL DEFAULT '', test jsonb,
  installed_at timestamptz, joined_at timestamptz, opened_at timestamptz,
  created_at timestamptz NOT NULL, created_by text NOT NULL, updated_at timestamptz NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS metal_host_active ON metal_hosts (service_id) WHERE state NOT IN ('open','cancelled');
CREATE UNIQUE INDEX IF NOT EXISTS metal_host_node ON metal_hosts (service_id, node) WHERE state <> 'cancelled';
CREATE INDEX IF NOT EXISTS metal_host_closed ON metal_hosts (service_id) WHERE closed;
`

// ClosedNodes reads the latest committed gate, independent of a placement transaction's snapshot.
func (s *Store) ClosedNodes(ctx context.Context, serviceID string) ([]string, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT node FROM metal_hosts WHERE service_id=$1 AND closed`, serviceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// HostState is separate from stock state. A Proxmox node is never rental stock.
type HostState string

const (
	HostChecking   HostState = "checking"
	HostChecked    HostState = "checked"
	HostInstalling HostState = "installing"
	HostInstalled  HostState = "installed"
	HostJoining    HostState = "joining"
	HostTesting    HostState = "testing"
	HostTested     HostState = "tested"
	HostOpen       HostState = "open"
	HostStopped    HostState = "stopped"
	HostCancelled  HostState = "cancelled"
)

type Host struct {
	ID          string     `json:"id"`
	ServiceID   string     `json:"service_id"`
	Node        string     `json:"node"`
	Address     string     `json:"address"`
	Serial      string     `json:"serial"`
	DataMAC     string     `json:"data_mac"`
	SystemID    string     `json:"system_id"`
	BMCAddress  string     `json:"bmc_address"`
	State       HostState  `json:"state"`
	Closed      bool       `json:"closed"`
	Step        string     `json:"step,omitempty"`
	WaitingFor  string     `json:"waiting_for,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	RootDisk    string     `json:"root_disk,omitempty"`
	ApprovedBy  string     `json:"approved_by,omitempty"`
	ApprovedAt  *time.Time `json:"approved_at,omitempty"`
	InstalledAt *time.Time `json:"installed_at,omitempty"`
	JoinedAt    *time.Time `json:"joined_at,omitempty"`
	OpenedAt    *time.Time `json:"opened_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	CreatedBy   string     `json:"created_by"`
	Found       *HostFound `json:"found,omitempty"`
	Test        *HostTest  `json:"test,omitempty"`

	updated time.Time // of the last change of the host
	changed bool      // this call, not another replica, changed the host under its lock
}

// Changed reports whether a HostService transition changed the host, rather than accepting a repeat.
func (h Host) Changed() bool { return h.changed }

type HostFound struct {
	Check    int64           `json:"check"`
	At       time.Time       `json:"at"`
	Hardware ironic.Hardware `json:"hardware"`
	MACs     []string        `json:"macs"`
	Disks    []HostDisk      `json:"disks"`
}

type HostDisk struct {
	Name      string `json:"name"`
	Serial    string `json:"serial"`
	SizeBytes int64  `json:"size_bytes"`
}

type HostTest struct {
	State     string    `json:"state"` // running, passed, failed or error
	StartedAt time.Time `json:"started_at"`
	Step      string    `json:"step,omitempty"`
	Message   string    `json:"message,omitempty"`
	Left      []string  `json:"left,omitempty"`
}

// NewHost carries write-only login settings as well as the claimed identity.
type NewHost struct {
	Node        string `json:"node"`
	Serial      string `json:"serial"`
	Address     string `json:"address"`
	DataMAC     string `json:"data_mac"`
	BMCAddress  string `json:"bmc_address"`
	SystemID    string `json:"system_id"`
	BMCUsername string `json:"bmc_username"`
	BMCPassword string `json:"bmc_password"`
}

// hostIdentity has no rental wire keys; encoding an Identity would put empty values in their unique indexes.
type hostIdentity struct {
	Site     string `json:"site"`
	Serial   string `json:"serial"`
	SystemID string `json:"system_id"`
	DataMAC  string `json:"data_mac"`
}

const notHost = `NOT EXISTS (SELECT 1 FROM metal_hosts h WHERE h.machine_id=metal_machines.id)`
const hostNotRental = "a Proxmox node, see New nodes"

const hosts = `SELECT h.machine_id,h.service_id,h.node,h.address,m.identity->>'serial',m.identity->>'data_mac',
m.identity->>'system_id',m.bmc_address,h.state,h.closed,coalesce(j.progress->>'step',''),coalesce(j.progress->>'waiting_for',''),
h.reason,m.root_disk,coalesce(h.approval->>'by',''),(h.approval->>'at')::timestamptz,h.installed_at,h.joined_at,h.opened_at,
h.created_at,h.created_by,h.found,h.test,h.updated_at FROM metal_hosts h JOIN metal_machines m ON m.id=h.machine_id
LEFT JOIN metal_maintenance j ON j.machine_id=h.machine_id AND j.ended_at IS NULL`

const siteHost = hosts + ` WHERE h.machine_id=$1 AND h.service_id=$2 AND m.identity->>'site'=$3`

func scanHost(row row) (h Host, err error) {
	err = row.Scan(&h.ID, &h.ServiceID, &h.Node, &h.Address, &h.Serial, &h.DataMAC, &h.SystemID, &h.BMCAddress,
		&h.State, &h.Closed, &h.Step, &h.WaitingFor, &h.Reason, &h.RootDisk, &h.ApprovedBy, &h.ApprovedAt,
		&h.InstalledAt, &h.JoinedAt, &h.OpenedAt, &h.CreatedAt, &h.CreatedBy, &h.Found, &h.Test, &h.updated)
	return h, rowError(err)
}

func (s *Store) Host(ctx context.Context, id string) (Host, error) {
	read := s.db.Pool.QueryRow
	if tx, err := s.db.Tx(ctx); err == nil {
		read = tx.QueryRow
	}
	return scanHost(read(ctx, hosts+` WHERE h.machine_id=$1`, id))
}

// lockHost reads the host in a second statement: one that waits for the lock answers the new host with the maintenance
// it saw before the wait.
func (s *Store) lockHost(ctx context.Context, tx pgx.Tx, id string, w Wiring) (Host, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM metal_hosts WHERE machine_id=$1 FOR UPDATE`, id); err != nil {
		return Host{}, err
	}
	return scanHost(tx.QueryRow(ctx, siteHost, id, w.ServiceID, w.Site))
}

const isHost = `SELECT EXISTS(SELECT 1 FROM metal_hosts WHERE machine_id=$1)`

func refuseHost(query row) error {
	var found bool
	if err := query.Scan(&found); err != nil {
		return err
	}
	if found {
		return fmt.Errorf("%w: %s", ErrConflict, hostNotRental)
	}
	return nil
}

func (r *Maintainer) hostNetwork(address string) (ip netip.Addr, cidr netip.Prefix, gateway netip.Addr, err error) {
	if r.Hosts == nil {
		return ip, cidr, gateway, fmt.Errorf("%w: new nodes are not enabled", ErrConflict)
	}
	ip, _ = netip.ParseAddr(address)
	cidr, _ = netip.ParsePrefix(r.Hosts.CIDR)
	gateway, _ = netip.ParseAddr(r.Hosts.Gateway)
	if !ip.Is4() || !cidr.Contains(ip) || ip == cidr.Masked().Addr() || !cidr.Contains(ip.Next()) || ip == gateway {
		err = fmt.Errorf("%w: the address must be a usable host address in hosts.cidr and not hosts.gateway", ErrInvalid)
	}
	return
}

// checkHostFence checks the same fence as rentals but reports an unavailable engine as an upstream error.
func (s *Store) checkHostFence(ctx context.Context) error {
	err := s.fenceWriteError(ctx)
	if engineUnread(err) {
		return unreadHost("could not compare the records of the install engine")
	}
	return err
}

// lockHostFence rechecks the database fence after the live check, and holds it until the change commits.
func lockHostFence(ctx context.Context, tx pgx.Tx) error {
	var open bool
	if err := tx.QueryRow(ctx, `SELECT closed_at IS NULL AND server=`+databaseServer+` FROM metal_fence FOR SHARE`).Scan(&open); err != nil {
		return err
	}
	if !open {
		return fmt.Errorf("%w: %s", ErrConflict, fenceClosed)
	}
	return nil
}

func hostWriteError(err error) error {
	var e *pgconn.PgError
	if !errors.As(err, &e) || e.Code != "23505" {
		return err
	}
	switch e.ConstraintName {
	case "metal_used_serial":
		return fmt.Errorf("%w: another machine uses this chassis serial", ErrConflict)
	case "metal_used_mac":
		return fmt.Errorf("%w: another machine uses this data MAC", ErrConflict)
	case "metal_host_node":
		return fmt.Errorf("%w: this node name is already in use", ErrConflict)
	case "metal_host_active":
		return fmt.Errorf("%w: another new node is still on its way for this provider", ErrConflict)
	case "metal_maintenance_agent":
		return fmt.Errorf("%w: the host address is in use by another maintenance", ErrConflict)
	default:
		return ErrConflict
	}
}

// proxmoxProviders tells the registered Proxmox providers and the connection of each.
func proxmoxProviders(ctx context.Context, es *externalservice.Service, target string) (map[string]string, error) {
	rows, err := es.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range rows {
		if e.IsProxmox() {
			if e.ID == target {
				if err := e.PVENetworkConfig().CheckHostProbe(); err != nil {
					return nil, hostConflict("cannot test a new node: %v", err)
				}
			}
			out[e.ID] = e.ObservationGeneration
		}
	}
	return out, nil
}

// EnrollHost checks the claimed identity and queues a read-only inspection of the disks.
func (r *Maintainer) EnrollHost(ctx context.Context, in NewHost, actor string, es *externalservice.Service) (Host, error) {
	ip, _, _, err := r.hostNetwork(in.Address)
	if err != nil {
		return Host{}, err
	}
	mac, err := dataMAC(in.DataMAC)
	if err != nil || !ValidNodeName(in.Node) || !validID(in.Serial) || !validID(in.SystemID) || actor == "" ||
		!validBMC(in.BMCAddress, in.BMCUsername, in.BMCPassword) {
		return Host{}, ErrInvalid
	}
	switch in.Node {
	case "all", "ungrouped", "localhost", "pve", "mgmt":
		return Host{}, fmt.Errorf("%w: the node name %q is reserved by the installer inventory", ErrInvalid, in.Node)
	}
	u, _ := url.Parse(in.BMCAddress)
	if bmc, _ := netip.ParseAddr(u.Hostname()); bmc.Unmap() == ip {
		return Host{}, fmt.Errorf("%w: the BMC address must differ from the host address", ErrInvalid)
	}
	if r.Fleet == nil || r.Jobs == nil {
		return Host{}, fmt.Errorf("%w: new node checks are not running", ErrConflict)
	}
	secret, err := encryptBMC(es, in.BMCPassword)
	if err != nil {
		return Host{}, err
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return Host{}, err
	}
	h := Host{ID: pgdoc.NewID(), ServiceID: r.Wiring.ServiceID, Node: in.Node, Address: ip.String()}
	checked, err := proxmoxProviders(ctx, es, h.ServiceID)
	if err != nil {
		return Host{}, err
	}
	if err := r.checkHostMembers(ctx, h, nil); err != nil {
		return Host{}, err
	}
	s := r.Store
	if err := s.checkHostFence(ctx); err != nil {
		return Host{}, err
	}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		// The providers that were checked stay until the host is there, which then holds its own.
		if err := s.db.LockXact(ctx, externalservice.PVEProvidersLock); err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		if err := lockHostFence(ctx, tx); err != nil {
			return err
		}
		providers, err := proxmoxProviders(ctx, es, h.ServiceID)
		if err != nil {
			return err
		}
		if _, ok := providers[h.ServiceID]; !ok || !maps.Equal(providers, checked) {
			return fmt.Errorf("%w: a Proxmox provider was added, changed or deleted during the check. Try again", ErrConflict)
		}
		now := time.Now().UTC()
		_, err = tx.Exec(ctx, `INSERT INTO metal_machines (id,identity,qualification_ref,enrolled_at,enrolled_by,stock_state,node_uuid,bmc_address,bmc_username,bmc_secret)
VALUES ($1,$2,'',$3,$4,'preparing',$5,$6,$7,$8)`, h.ID, hostIdentity{r.Wiring.Site, in.Serial, in.SystemID, mac}, now, actor,
			uuid.NewString(), in.BMCAddress, in.BMCUsername, secret)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO metal_hosts (machine_id,service_id,node,address,state,created_at,created_by,updated_at)
VALUES ($1,$2,$3,$4,'checking',$5,$6,$5)`, h.ID, h.ServiceID, h.Node, h.Address, now, actor); err != nil {
			return err
		}
		if _, err := r.holdHost(ctx, tx, h, actor, stepHostEnroll); err != nil {
			return err
		}
		h, err = s.Host(ctx, h.ID)
		return err
	})
	if err != nil {
		return Host{}, hostWriteError(err)
	}
	return h, nil
}

func (r *Maintainer) holdHost(ctx context.Context, tx pgx.Tx, h Host, actor, step string) (Maintenance, error) {
	return r.Store.hold(ctx, tx, r.Jobs, r.Wiring, r.Network, Maintenance{
		MachineID: h.ID, Address: h.Address, StartedBy: actor, Progress: Progress{Step: step},
	})
}

// HostApproval authorizes erasing one disk from one inspection of this chassis.
type HostApproval struct {
	Serial   string `json:"serial"`
	RootDisk string `json:"root_disk"`
	Check    int64  `json:"check"`
}

type hostApprovalRecord struct {
	HostApproval
	Disks []HostDisk `json:"disks"`
	By    string     `json:"by"`
	At    time.Time  `json:"at"`
}

func (in HostApproval) validate(h Host) error {
	switch {
	case h.State != HostChecked && h.State != HostInstalling || h.InstalledAt != nil:
		return fmt.Errorf("%w: only a checked server can be installed", ErrConflict)
	case in.Serial != h.Serial:
		return fmt.Errorf("%w: the typed chassis serial does not match", ErrConflict)
	case h.Found == nil || in.Check != h.Found.Check:
		return fmt.Errorf("%w: the server needs approval for its latest check", ErrConflict)
	case !ValidDiskFilter(in.RootDisk) || !slices.Contains(hostDiskSerials(h.Found.Disks), in.RootDisk):
		return fmt.Errorf("%w: choose a disk from this check with a literal serial", ErrConflict)
	case h.State == HostInstalling && h.RootDisk != in.RootDisk:
		return fmt.Errorf("%w: another disk was approved for this installation", ErrConflict)
	}
	return nil
}

// Check again at insertion and boot: the job can resume hours after approval or inspection.
func (r *Maintainer) hostInstallReady(ctx context.Context, h Host) error {
	if r.HostMedia == nil || r.HostMedia.Ready(ctx) != nil {
		return fmt.Errorf("%w: the Proxmox install image is missing, changed or has no unique answer marker. Run make server-media and check hosts.isoSHA256", ErrConflict)
	}
	if h.Found == nil || len(h.Found.Disks) == 0 {
		return hostConflict("the server has no checked disk inventory")
	}
	return r.checkHostMembers(ctx, h, hostDiskSerials(h.Found.Disks))
}

// ApproveHost records the approval and starts its job together. A repeat while installing changes nothing.
func (r *Maintainer) ApproveHost(ctx context.Context, id string, in HostApproval, actor string) (Host, bool, error) {
	if r.Hosts == nil || r.Fleet == nil || r.Jobs == nil {
		return Host{}, false, fmt.Errorf("%w: new node installations are not running", ErrConflict)
	}
	if !validID(id) || actor == "" {
		return Host{}, false, ErrInvalid
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return Host{}, false, err
	}
	s := r.Store
	h, err := scanHost(s.db.Pool.QueryRow(ctx, siteHost, id, r.Wiring.ServiceID, r.Wiring.Site))
	if err != nil {
		return Host{}, false, err
	}
	check := func(ctx context.Context, h Host) error {
		if err := in.validate(h); err != nil || h.State == HostInstalling {
			return err
		}
		return r.hostInstallReady(ctx, h)
	}
	if err := check(ctx, h); err != nil {
		return Host{}, false, err
	}
	if h.State == HostInstalling {
		return h, false, nil
	}
	hash, err := NewRootHash()
	if err != nil {
		return Host{}, false, err
	}
	if err := s.checkHostFence(ctx); err != nil {
		return Host{}, false, err
	}
	changed := false
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		if err := lockHostFence(ctx, tx); err != nil {
			return err
		}
		locked, err := scanHost(tx.QueryRow(ctx, siteHost+` FOR UPDATE OF h,m`, id, r.Wiring.ServiceID, r.Wiring.Site))
		if err != nil {
			return err
		}
		if err := check(ctx, locked); err != nil {
			return err
		}
		if !slices.Equal(h.Found.Disks, locked.Found.Disks) {
			return fmt.Errorf("%w: the disks changed during approval", ErrConflict)
		}
		if locked.State == HostChecked {
			a := hostApprovalRecord{in, locked.Found.Disks, actor, time.Now().UTC()}
			if _, err := tx.Exec(ctx, `UPDATE metal_hosts SET state='installing',approval=$2,root_hash=$3,updated_at=clock_timestamp() WHERE machine_id=$1`, id, a, hash); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE metal_machines SET root_disk=$2 WHERE id=$1`, id, in.RootDisk); err != nil {
				return err
			}
			if _, err := r.holdHost(ctx, tx, locked, actor, stepHostInstallEnroll); err != nil {
				return err
			}
			changed = true
		}
		h, err = s.Host(ctx, id)
		return err
	})
	if err != nil {
		return Host{}, false, hostWriteError(err)
	}
	return h, changed, nil
}

// RecheckHost discards the old discovery and approval, and starts another inspection without changing the identity.
func (r *Maintainer) RecheckHost(ctx context.Context, id, actor string) (Host, error) {
	return r.recheckHost(ctx, id, actor, false)
}

func (r *Maintainer) recheckHost(ctx context.Context, id, actor string, stoppedOnly bool) (Host, error) {
	if r.Hosts == nil || r.Fleet == nil || r.Jobs == nil {
		return Host{}, fmt.Errorf("%w: new node checks are not running", ErrConflict)
	}
	if !validID(id) || actor == "" {
		return Host{}, ErrInvalid
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return Host{}, err
	}
	s := r.Store
	if err := s.checkHostFence(ctx); err != nil {
		return Host{}, err
	}
	var h Host
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		if err := lockHostFence(ctx, tx); err != nil {
			return err
		}
		h, err = s.lockHost(ctx, tx, id, r.Wiring)
		if err != nil {
			return err
		}
		if stoppedOnly && h.State != HostStopped {
			return h.notFor("retried")
		}
		if h.InstalledAt != nil || (h.State != HostChecked && h.State != HostStopped) || (h.Step != "" && h.Step != stepQuarantined) {
			return fmt.Errorf("%w: only a checked or stopped node with no installation or work in progress can be checked again", ErrConflict)
		}
		if _, _, _, err := r.hostNetwork(h.Address); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE metal_hosts SET state='checking',reason='',found=NULL,approval=NULL,root_hash='',updated_at=clock_timestamp() WHERE machine_id=$1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE metal_machines SET stock_state='preparing',stock_reason='',root_disk='' WHERE id=$1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM metal_machine_disks WHERE machine_id=$1`, id); err != nil {
			return err
		}
		if _, err := r.holdHost(ctx, tx, h, actor, stepHostEnroll); err != nil {
			return err
		}
		h, err = s.Host(ctx, id)
		h.changed = err == nil
		return err
	})
	if err != nil {
		return Host{}, hostWriteError(err)
	}
	return h, nil
}
