package metal

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const (
	activeLease    = `assignment_state NOT IN ('retired','returned')`
	activeDelivery = `phase NOT IN ('permanently_retired','returned')`
)

// The state-column rename also fences older binaries: their lease writes and
// deletion checks fail closed, and their Ensure cannot recreate the old index.
// Keep the migration under Ensure's existing advisory lock and transaction.
const stockSchema = `
ALTER TABLE metal_machines ADD COLUMN IF NOT EXISTS class text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS node_uuid text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS bmc_address text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS bmc_username text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS bmc_secret text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS root_disk text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS stock_state text NOT NULL DEFAULT 'enrolled'
    CHECK (stock_state IN ('enrolled','preparing','available','leased','cleaning','quarantined','retired')),
  ADD COLUMN IF NOT EXISTS stock_reason text NOT NULL DEFAULT '';
DO $$ BEGIN
  IF EXISTS (SELECT FROM pg_attribute WHERE attrelid='metal_leases'::regclass AND attname='state' AND NOT attisdropped) THEN
    ALTER TABLE metal_leases RENAME COLUMN state TO assignment_state;
    DROP INDEX IF EXISTS metal_live_project;
    ALTER TABLE metal_leases DROP CONSTRAINT IF EXISTS metal_leases_machine_id_key,
      DROP CONSTRAINT IF EXISTS metal_leases_state_check,
      ADD COLUMN assignment_mode text NOT NULL DEFAULT 'dedicated',
      ADD COLUMN rental_order jsonb,
      ADD CONSTRAINT metal_assignment_check CHECK (
        assignment_state IN ('reserved','offline_handover_verified','returning','quarantined','retired','returned') AND
        (assignment_mode='dedicated' AND assignment_state <> 'returned' AND rental_order IS NULL OR
         assignment_mode='rental' AND assignment_state <> 'retired' AND rental_order IS NOT NULL));
    ALTER TABLE metal_deliveries DROP CONSTRAINT IF EXISTS metal_deliveries_site_node_uuid_key,
      DROP CONSTRAINT IF EXISTS metal_deliveries_phase_check,
      ADD CONSTRAINT metal_delivery_phase_check CHECK (phase IN
        ('awaiting_boot_proof','delivered','return_held','isolated','quarantined','permanently_retired','returned'));
    UPDATE metal_machines m SET stock_state=CASE WHEN l.assignment_state='retired' THEN 'retired' ELSE 'leased' END,
      node_uuid=COALESCE(d.node_uuid,'') FROM metal_leases l LEFT JOIN metal_deliveries d ON d.lease_id=l.id
      WHERE l.machine_id=m.id;
  END IF;
END $$;
CREATE UNIQUE INDEX IF NOT EXISTS metal_live_machine ON metal_leases (machine_id) WHERE ` + activeLease + `;
CREATE UNIQUE INDEX IF NOT EXISTS metal_dedicated_machine ON metal_leases (machine_id) WHERE assignment_mode='dedicated';
CREATE UNIQUE INDEX IF NOT EXISTS metal_live_dedicated_project ON metal_leases (project_id) WHERE assignment_mode='dedicated' AND ` + activeLease + `;
CREATE INDEX IF NOT EXISTS metal_live_project_lookup ON metal_leases (project_id,id) WHERE ` + activeLease + `;
CREATE UNIQUE INDEX IF NOT EXISTS metal_live_delivery_node ON metal_deliveries (site,node_uuid) WHERE ` + activeDelivery + `;
CREATE UNIQUE INDEX IF NOT EXISTS metal_stock_node ON metal_machines ((identity->>'site'),node_uuid) WHERE node_uuid <> '';
DROP INDEX IF EXISTS metal_machine_serial, metal_machine_mac, metal_machine_switch_port, metal_machine_wire;
CREATE UNIQUE INDEX IF NOT EXISTS metal_used_serial ON metal_machines ((identity->>'serial')) WHERE stock_state <> 'retired';
CREATE UNIQUE INDEX IF NOT EXISTS metal_used_mac ON metal_machines ((identity->>'data_mac')) WHERE stock_state <> 'retired';
CREATE UNIQUE INDEX IF NOT EXISTS metal_used_switch_port ON metal_machines ((identity->>'site'), (identity->>'switch'), (identity->>'switch_port')) WHERE stock_state <> 'retired';
CREATE UNIQUE INDEX IF NOT EXISTS metal_used_wire ON metal_machines ((identity->>'site'), (identity->>'wire_vlan')) WHERE stock_state <> 'retired';
CREATE INDEX IF NOT EXISTS metal_available_stock ON metal_machines ((identity->>'site'),class,id) WHERE stock_state='available';
CREATE TABLE IF NOT EXISTS metal_project_limits (
  project_id text PRIMARY KEY REFERENCES "project"(id) ON DELETE CASCADE,
  max_machines integer NOT NULL CHECK (max_machines >= 0)
);`

// EngineSettings is write-only. Neither the input password nor its ciphertext
// is part of the DTO used to return machine records.
type EngineSettings struct {
	Class       string `json:"class"`
	BMCAddress  string `json:"bmc_address"`
	BMCUsername string `json:"bmc_username"`
	BMCPassword string `json:"bmc_password"`
	RootDisk    string `json:"root_disk"`
}

func (s *Store) ConfigureEngine(ctx context.Context, site, id string, in EngineSettings, es *externalservice.Service) (Machine, error) {
	u, err := url.Parse(in.BMCAddress)
	if !validID(id) || !validID(site) || !validID(in.Class) || !validID(in.RootDisk) ||
		len(in.BMCAddress) > 2048 || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") ||
		strings.TrimSpace(in.BMCUsername) == "" || len(in.BMCUsername) > 256 || strings.ContainsRune(in.BMCUsername, 0) ||
		in.BMCPassword == "" || len(in.BMCPassword) > 4096 || strings.ContainsRune(in.BMCPassword, 0) {
		return Machine{}, ErrInvalid
	}
	// EncryptSecret intentionally falls back to its input when encryption is
	// unavailable. Never persist that fallback for a BMC credential.
	if es == nil {
		return Machine{}, errors.New("Metal BMC encryption is unavailable")
	}
	secret, ok := es.EncryptSecret(in.BMCPassword).(string)
	if !ok || secret == "" || secret == in.BMCPassword {
		return Machine{}, errors.New("Metal BMC encryption is unavailable")
	}
	var m Machine
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		m, err = machine(tx.QueryRow(ctx, machines+` WHERE id=$1 AND identity->>'site'=$2 FOR UPDATE`, id, site))
		if err != nil {
			return err
		}
		if m.StockState == StockQuarantined { // a wrong address or login must not hold a machine for ever
			held, err := scanMaintenance(tx.QueryRow(ctx, maintenances+` WHERE machine_id=$1 AND ended_at IS NULL`, id))
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if err := releasable(ctx, tx, m, held); err != nil {
				return err
			}
		} else if m.StockState != StockEnrolled || m.NodeUUID != "" {
			return ErrConflict
		}
		if !slices.Contains(m.Identity.DiskSerials, in.RootDisk) {
			return fmt.Errorf("%w: root disk was not enrolled", ErrInvalid)
		}
		_, err = tx.Exec(ctx, `UPDATE metal_machines SET class=$2,bmc_address=$3,bmc_username=$4,bmc_secret=$5,root_disk=$6 WHERE id=$1`,
			id, in.Class, in.BMCAddress, in.BMCUsername, secret, in.RootDisk)
		m.Class, m.RootDisk = in.Class, in.RootDisk
		return err
	})
	if err != nil {
		return Machine{}, err
	}
	return m, nil
}

func (s *Store) Stock(ctx context.Context, site, marker string, limit int) ([]Machine, error) {
	rows, err := s.db.Pool.Query(ctx, machines+` WHERE identity->>'site'=$1 AND class <> '' AND id >= $2 ORDER BY id LIMIT $3`, site, marker, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Machine, error) { return machine(row) })
}

// ProjectLimit is a project approved for rentals and the machines it holds now.
type ProjectLimit struct {
	ProjectID   string `json:"project_id"`
	MaxMachines int32  `json:"max_machines"`
	Rentals     int64  `json:"rentals"`
}

func (s *Store) ProjectLimits(ctx context.Context, marker string, limit int) ([]ProjectLimit, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT project_id, max_machines, (SELECT count(*) FROM metal_leases l
WHERE l.project_id=p.project_id AND assignment_mode='rental' AND `+activeLease+`)
FROM metal_project_limits p WHERE project_id >= $1 ORDER BY project_id LIMIT $2`, marker, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ProjectLimit])
}

func (s *Store) SetProjectLimit(ctx context.Context, projectID string, maxMachines int32) error {
	if !validID(projectID) || maxMachines < 0 {
		return ErrInvalid
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := s.lockProject(ctx, projectID); err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO metal_project_limits(project_id,max_machines) VALUES ($1,$2)
ON CONFLICT (project_id) DO UPDATE SET max_machines=EXCLUDED.max_machines`, projectID, maxMachines)
		return err
	})
}

// RentalSelection is the frozen order: a repeat with the same request ID must be equal to it. Install checks and uses
// the fields after Class.
type RentalSelection struct {
	Site    string `json:"site"`
	Class   string `json:"class"`
	Name    string `json:"name,omitempty"`     // host name
	Image   string `json:"image,omitempty"`    // slug of the site file
	Network string `json:"network,omitempty"`  // VNet that the customer chose
	KeyName string `json:"key_name,omitempty"` // of the customer's key pair, when he named one
	SSHKey  string `json:"ssh_key,omitempty"`  // public
}

// Why an order is refused, for an answer to the customer in other words. Each is an ErrConflict.
var (
	ErrNotApproved = fmt.Errorf("%w: project is not approved for Metal rentals", ErrConflict)
	ErrLimit       = fmt.Errorf("%w: project Metal rental limit reached", ErrConflict)
	ErrNoStock     = fmt.Errorf("%w: no available Metal stock for this class", ErrConflict)
	// ErrSiteBusy bounds the work at a site: the agent addresses of its file are the machines it works on at one time.
	ErrSiteBusy = fmt.Errorf("%w: every agent address of the site file is held", ErrConflict)
	ErrOnHold   = fmt.Errorf("%w: installations are on hold at this site until the records of the engine and the portal agree", ErrConflict)
)

// rentable is stock that a class order may take. A machine with recorded GPUs waits for a count of its cards in the
// project's quota.
const rentable = `stock_state='available' AND node_uuid <> ''
AND NOT EXISTS (SELECT 1 FROM metal_gpu_inventories g WHERE g.machine_id=metal_machines.id AND g.card_count > 0)`

// StockNodes lists, by class, the qualified Proxmox nodes on which a machine can be rented now.
func (s *Store) StockNodes(ctx context.Context, site string) (map[string][]string, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT DISTINCT class, node FROM metal_machines JOIN metal_qualifications q
ON q.site=identity->>'site' AND q.node=identity->>'proxmox_node' AND coalesce(q.record->>'ended','')=''
WHERE q.site=$1 AND `+rentable+` ORDER BY 1,2`, site)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	var class, node string
	_, err = pgx.ForEachRow(rows, []any{&class, &node}, func() error {
		out[class] = append(out[class], node)
		return nil
	})
	return out, err
}

// ProjectLimit is how many machines a project may rent, ErrNotApproved without a limit record.
func (s *Store) ProjectLimit(ctx context.Context, projectID string) (n int32, err error) {
	return projectLimit(s.db.Pool.QueryRow(ctx, limitSQL, projectID))
}

const limitSQL = `SELECT max_machines FROM metal_project_limits WHERE project_id=$1`

func projectLimit(row row) (n int32, err error) {
	if err = row.Scan(&n); errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotApproved
	}
	return n, err
}

// ReserveClass joins an existing transaction so the order writer can hold the
// address and queue the install in the same commit. It performs no remote I/O. The
// machine is on one of the nodes, which the caller has just checked; none = any.
func (s *Store) ReserveClass(ctx context.Context, projectID string, in RentalSelection, requestID, actor string, nodes ...string) (Lease, bool, error) {
	if !validID(projectID) || !validID(in.Site) || !validID(in.Class) || !validID(requestID) || actor == "" {
		return Lease{}, false, ErrInvalid
	}
	var l Lease
	var created bool
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		status, err := s.lockProject(ctx, projectID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err = lease(tx.QueryRow(ctx, leases+` WHERE project_id=$1 AND request_id=$2`, projectID, requestID))
		if err == nil {
			if l.Mode != Rental || l.rentalOrder == nil || *l.rentalOrder != in {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if status != "ENABLED" {
			return ErrSuspended
		}
		maxMachines, err := projectLimit(tx.QueryRow(ctx, limitSQL, projectID))
		if err != nil {
			return err
		}
		var count int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM metal_leases WHERE project_id=$1 AND assignment_mode='rental' AND `+activeLease, projectID).Scan(&count); err != nil {
			return err
		}
		if count >= int64(maxMachines) {
			return ErrLimit
		}
		// A machine whose cards nobody recorded cannot be installed, see cardInventory. It must not hold up its class.
		var machineID string
		err = tx.QueryRow(ctx, `SELECT id FROM metal_machines WHERE identity->>'site'=$1 AND class=$2 AND `+rentable+`
AND NOT EXISTS (SELECT 1 FROM metal_bios b WHERE b.machine_id=metal_machines.id
  AND jsonb_typeof(b.hardware->'cards')='array' AND b.hardware->'cards' <> '[]'
  AND NOT EXISTS (SELECT 1 FROM metal_gpu_inventories i WHERE i.machine_id=b.machine_id))
AND (cardinality($3::text[])=0 OR identity->>'proxmox_node'=ANY($3)) ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED`, in.Site, in.Class, append([]string{}, nodes...)).Scan(&machineID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoStock
		}
		if err != nil {
			return err
		}
		l, err = lease(tx.QueryRow(ctx, `INSERT INTO metal_leases
(id, project_id, machine_id, request_id, approval_ref, assignment_state, created_at, created_by, assignment_mode, rental_order)
VALUES ($1,$2,$3,$4,'','reserved',$5,$6,'rental',$7) RETURNING `+leaseColumns,
			pgdoc.NewID(), projectID, machineID, requestID, time.Now().UTC(), actor, in))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE metal_machines SET stock_state=$2 WHERE id=$1`, machineID, StockLeased)
		created = err == nil
		return err
	})
	if err != nil {
		return Lease{}, false, writeError(err)
	}
	return l, created, nil
}

func (s *Store) retireDedicated(ctx context.Context, tx pgx.Tx, l Lease) error {
	if err := s.releaseNetwork(ctx, tx, l); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE metal_machines SET stock_state=$2 WHERE id=$1`, l.MachineID, StockRetired)
	return err
}

// finishRentalReturn is the clean worker's commit step, not an operator
// transition. The worker must already have verified the exact generation's
// isolation, full-device erase and restored baseline before calling it. proof
// names that evidence for the last receipt.
func (s *Store) finishRentalReturn(ctx context.Context, expected Lease, ref string, proof DeliveryProof, actor string) error {
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := s.lockProject(ctx, expected.ProjectID); err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 AND project_id=$2 FOR UPDATE`, expected.ID, expected.ProjectID))
		if err != nil {
			return err
		}
		if l.Mode != Rental || l.Generation != expected.Generation || l.MachineID != expected.MachineID {
			return ErrConflict
		}
		if l.State == Returned && l.Revision == expected.Revision+1 {
			return nil
		}
		if l.State != Returning || l.Revision != expected.Revision {
			return ErrConflict
		}
		if err := guardWorkerReturn(ctx, tx, l.ID); err != nil {
			return err
		}
		m, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1 FOR UPDATE`, l.MachineID))
		if err != nil {
			return err
		}
		if m.StockState != StockCleaning || m.NodeUUID == "" || l.rentalOrder == nil ||
			m.Identity.Site != l.rentalOrder.Site || m.Class != l.rentalOrder.Class {
			return ErrConflict
		}
		var phase DeliveryPhase
		var site, node string
		// The authorized return made this row, also for an install that was cancelled before any other checkpoint.
		if err := tx.QueryRow(ctx, `SELECT phase,site,node_uuid FROM metal_deliveries WHERE lease_id=$1`, l.ID).Scan(&phase, &site, &node); err != nil {
			return rowError(err)
		}
		if phase != Isolated || site != m.Identity.Site || node != m.NodeUUID {
			return ErrConflict
		}
		if err := s.releaseNetwork(ctx, tx, l); err != nil {
			return err
		}
		e := rentalEvidence(l, m, ReturnToStock, ref, &proof)
		e.Phase, e.Outcome = DeliveryReturned, "verified"
		if _, err := recordDelivery(ctx, tx, l, Returned, e, actor); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE metal_machines SET stock_state=$2,stock_reason='' WHERE id=$1`, m.ID, StockAvailable)
		return err
	})
}
