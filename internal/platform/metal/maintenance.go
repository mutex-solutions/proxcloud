package metal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A maintenance is the time in which the portal itself holds a machine: no project has it. The generation fences its
// port VM, its agent address and its job. The row stays held until the machine is stock or an operator releases it.
const maintenanceSchema = `
CREATE TABLE IF NOT EXISTS metal_maintenance (
  generation bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  machine_id text NOT NULL REFERENCES metal_machines(id),
  site text NOT NULL, service_id text NOT NULL, address text NOT NULL,
  started_at timestamptz NOT NULL, started_by text NOT NULL, evidence_ref text NOT NULL,
  progress jsonb NOT NULL, work jsonb NOT NULL, port_identity jsonb, ended_at timestamptz,
  CHECK (ended_at IS NULL OR port_identity IS NULL)
);
CREATE UNIQUE INDEX IF NOT EXISTS metal_maintenance_machine ON metal_maintenance (machine_id) WHERE ended_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS metal_maintenance_address ON metal_maintenance (site,address) WHERE ended_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS metal_maintenance_port_vm ON metal_maintenance (service_id,(port_identity->>'VMID')) WHERE port_identity IS NOT NULL;`

// ServiceNetwork is the install and cleaning network of the site file.
type ServiceNetwork struct {
	Bridge      string
	CIDR        netip.Prefix
	Gateway     netip.Addr
	First, Last netip.Addr // of the agents
	pve.MetalMaintenance
}

// DiskProof is the result for one disk, by its serial.
type DiskProof struct {
	Device      string     `json:"device"`
	SizeBytes   int64      `json:"size_bytes"`
	EraseRef    string     `json:"erase_ref,omitempty"` // entry of the engine's history that ended the erase
	ErasedAt    string     `json:"erased_at,omitempty"`
	ConfirmedAt *time.Time `json:"confirmed_at,omitempty"` // the disk was found again, unchanged, after the erase
}

// Progress is what an operator sees of a maintenance.
type Progress struct {
	Step    string               `json:"step"`
	Since   time.Time            `json:"since"`
	Waiting string               `json:"waiting_for,omitempty"`
	Reason  string               `json:"reason,omitempty"` // why the machine is quarantined
	Disks   map[string]DiskProof `json:"disks,omitempty"`
}

// maintenanceWork is saved before a request leaves and read before it is repeated.
type maintenanceWork struct {
	Sent        *time.Time `json:"sent,omitempty"`       // the request of this step
	Mark        string     `json:"mark,omitempty"`       // what the engine showed before it
	Tries       int        `json:"tries,omitempty"`      // in this step
	Erases      int        `json:"erases,omitempty"`     // in this maintenance
	Port        bool       `json:"port,omitempty"`       // a port VM may exist
	Identified  bool       `json:"identified,omitempty"` // an inspection found the enrolled machine behind this BMC
	Inspected   string     `json:"inspected,omitempty"`  // that inspection, by the engine's clock
	InspectedAt time.Time  `json:"inspectedAt,omitzero"` // and by ours
}

type Maintenance struct {
	MachineID   string     `json:"machine_id"`
	Generation  int64      `json:"generation"`
	Address     string     `json:"agent_address"`
	StartedAt   time.Time  `json:"started_at"`
	StartedBy   string     `json:"started_by"`
	EvidenceRef string     `json:"evidence_ref,omitempty"` // of the release from quarantine that started it
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	Progress
	work maintenanceWork
	port bool
}

const maintenances = `SELECT machine_id,generation,address,started_at,started_by,evidence_ref,ended_at,progress,work,port_identity IS NOT NULL FROM metal_maintenance`

func scanMaintenance(row row) (m Maintenance, err error) {
	err = row.Scan(&m.MachineID, &m.Generation, &m.Address, &m.StartedAt, &m.StartedBy, &m.EvidenceRef, &m.EndedAt, &m.Progress, &m.work, &m.port)
	return m, rowError(err)
}

// Maintenance is the newest one of a machine, also after its end.
func (s *Store) Maintenance(ctx context.Context, machineID string) (Maintenance, error) {
	return scanMaintenance(s.db.Pool.QueryRow(ctx, maintenances+` WHERE machine_id=$1 ORDER BY generation DESC LIMIT 1`, machineID))
}

type machinePayload struct {
	MachineID  string `json:"machineId"`
	Generation int64  `json:"generation"`
}

func machineJobKey(m Maintenance) string { return fmt.Sprintf("%s/%d", m.MachineID, m.Generation) }

// beginMaintenance holds the machine and an agent address and queues the job in one transaction. evidence is empty for
// an enrolled machine and names the operator's finding for a quarantined one. A repeat answers what is under way.
func (s *Store) beginMaintenance(ctx context.Context, jobs *durablejobs.Store, w Wiring, net ServiceNetwork, id, evidence, actor string) (m Maintenance, created bool, err error) {
	if !validID(id) || actor == "" || evidence != "" && !validID(evidence) {
		return m, false, ErrInvalid
	}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockXact(ctx, "metal-agent-address:"+w.Site); err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		mc, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1 AND identity->>'site'=$2 FOR UPDATE`, id, w.Site))
		if err != nil {
			return err
		}
		held, err := scanMaintenance(tx.QueryRow(ctx, maintenances+` WHERE machine_id=$1 AND ended_at IS NULL`, id))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err == nil && mc.StockState == StockPreparing && held.EvidenceRef == evidence {
			m = held
			return nil
		}
		if evidence == "" {
			if mc.StockState != StockEnrolled || mc.Class == "" {
				return fmt.Errorf("%w: only an enrolled machine with engine settings can be prepared, this one is %s", ErrConflict, mc.StockState)
			}
		} else if err := releasable(ctx, tx, mc, held); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE metal_maintenance SET ended_at=clock_timestamp() WHERE machine_id=$1 AND ended_at IS NULL`, id); err != nil {
			return err
		}
		address, err := freeAgentAddress(ctx, tx, w.Site, net)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		m, err = scanMaintenance(tx.QueryRow(ctx, `WITH m AS (INSERT INTO metal_maintenance
(machine_id,site,service_id,address,started_at,started_by,evidence_ref,progress,work) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'{}') RETURNING *)
SELECT machine_id,generation,address,started_at,started_by,evidence_ref,ended_at,progress,work,false FROM m`,
			id, w.Site, w.ServiceID, address, now, actor, evidence, Progress{Step: stepEnroll, Since: now}))
		if err != nil {
			return err
		}
		// The engine's record gets this UUID. It is saved before the first request, so a repeat never makes a second record.
		if _, err := tx.Exec(ctx, `UPDATE metal_machines SET stock_state=$2,stock_reason='',node_uuid=$3 WHERE id=$1`, id, StockPreparing, cmp.Or(mc.NodeUUID, uuid.NewString())); err != nil {
			return err
		}
		payload, err := json.Marshal(machinePayload{id, m.Generation})
		if err != nil {
			return err
		}
		_, err = jobs.EnqueueTx(ctx, durablejobs.MetalMachine, machineJobKey(m), payload, 20)
		created = err == nil
		return err
	})
	if err != nil {
		return Maintenance{}, false, writeError(err)
	}
	return m, created, nil
}

func releasable(ctx context.Context, tx pgx.Tx, mc Machine, held Maintenance) error {
	if mc.StockState != StockQuarantined || mc.Class == "" {
		return fmt.Errorf("%w: the machine is %s, not quarantined", ErrConflict, mc.StockState)
	}
	var leased bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_leases WHERE machine_id=$1 AND `+activeLease+`)`, mc.ID).Scan(&leased); err != nil {
		return err
	}
	if leased {
		return fmt.Errorf("%w: the machine is still assigned", ErrConflict)
	}
	if held.Generation != 0 && (held.Step != stepQuarantined || held.port) {
		return fmt.Errorf("%w: the machine is still being isolated", ErrConflict)
	}
	return nil
}

func freeAgentAddress(ctx context.Context, tx pgx.Tx, site string, net ServiceNetwork) (string, error) {
	rows, err := tx.Query(ctx, `SELECT address FROM metal_maintenance WHERE site=$1 AND ended_at IS NULL`, site)
	if err != nil {
		return "", err
	}
	used, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, a := range used {
		taken[a] = true
	}
	for a := net.First; a.IsValid() && !net.Last.Less(a); a = a.Next() {
		if !taken[a.String()] {
			return a.String(), nil
		}
	}
	return "", fmt.Errorf("%w: every agent address of the site file is held", ErrConflict)
}

// saveMaintenance runs inside the job's Checkpoint or Complete: a run that lost its lease writes nothing.
func (s *Store) saveMaintenance(ctx context.Context, m Maintenance) error {
	return s.maintenanceExec(ctx, `UPDATE metal_maintenance SET progress=$2,work=$3 WHERE generation=$1 AND ended_at IS NULL`, m.Generation, m.Progress, m.work)
}

// quarantineMaintenance takes the machine out of preparation. Only an operator's release brings it back.
func (s *Store) quarantineMaintenance(ctx context.Context, m Maintenance) error {
	return s.maintenanceExec(ctx, `UPDATE metal_machines SET stock_state='quarantined',stock_reason=$2 WHERE id=$1 AND stock_state IN ('preparing','quarantined')`, m.MachineID, m.Reason)
}

// publishStock ends the maintenance and offers the machine in one transaction.
func (s *Store) publishStock(ctx context.Context, m Maintenance) error {
	m.Step, m.Since, m.Waiting = stepAvailable, time.Now().UTC(), ""
	if err := s.saveMaintenance(ctx, m); err != nil {
		return err
	}
	if err := s.maintenanceExec(ctx, `UPDATE metal_maintenance SET ended_at=clock_timestamp() WHERE generation=$1 AND ended_at IS NULL AND port_identity IS NULL`, m.Generation); err != nil {
		return err
	}
	return s.maintenanceExec(ctx, `UPDATE metal_machines SET stock_state='available',stock_reason='' WHERE id=$1 AND stock_state='preparing' AND node_uuid <> ''`, m.MachineID)
}

func (s *Store) maintenanceExec(ctx context.Context, sql string, args ...any) error {
	tx, err := s.db.Tx(ctx)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return err
}

// CheckMaintenance says that the machine is still in this maintenance and in nobody's hands. Ask before its port opens.
func (s *Store) CheckMaintenance(ctx context.Context, m Maintenance) error {
	var ok bool
	err := s.db.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_maintenance h JOIN metal_machines m ON m.id=h.machine_id
WHERE h.machine_id=$1 AND h.generation=$2 AND h.ended_at IS NULL AND m.stock_state='preparing'
AND NOT EXISTS (SELECT 1 FROM metal_leases WHERE machine_id=$1 AND `+activeLease+`))`, m.MachineID, m.Generation).Scan(&ok)
	if err == nil && !ok {
		return fmt.Errorf("%w: the machine is no longer in this maintenance", ErrConflict)
	}
	return err
}

// MaintenanceJournal keeps the identity of the port VM that belongs to one maintenance.
func (s *Store) MaintenanceJournal(m Maintenance) pve.MetalPortJournal {
	return maintenanceJournal{s, m.Generation}
}

type maintenanceJournal struct {
	s          *Store
	generation int64
}

func (j maintenanceJournal) PortIdentity(ctx context.Context, machineID string) (*pve.MetalPortIdentity, error) {
	var id *pve.MetalPortIdentity
	err := j.s.db.Pool.QueryRow(ctx, `SELECT port_identity FROM metal_maintenance WHERE machine_id=$1 AND generation=$2 AND ended_at IS NULL`, machineID, j.generation).Scan(&id)
	return id, rowError(err)
}

func (j maintenanceJournal) SavePortIdentity(ctx context.Context, id pve.MetalPortIdentity) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if !recordablePort(id) || id.ProjectID != "" || id.Generation != j.generation {
		return ErrInvalid
	}
	return j.exec(ctx, `UPDATE metal_maintenance h SET port_identity=$3 FROM metal_machines m
WHERE h.machine_id=$1 AND h.generation=$2 AND h.ended_at IS NULL AND h.port_identity IS NULL AND h.address=$4 AND h.service_id=$5
AND m.id=h.machine_id AND m.stock_state='preparing' AND m.identity->>'proxmox_node'=$6 AND m.identity->>'data_mac'=$7 AND m.identity->>'wire_vlan'=$8::int::text`,
		id.LeaseID, j.generation, id, id.IP, id.ServiceID, id.Node, id.MAC, id.WireVLAN)
}

func (j maintenanceJournal) ForgetPortIdentity(ctx context.Context, id pve.MetalPortIdentity) error {
	return j.exec(ctx, `UPDATE metal_maintenance SET port_identity=NULL WHERE machine_id=$1 AND generation=$2 AND port_identity=$3`, id.LeaseID, j.generation, id)
}

func (j maintenanceJournal) exec(ctx context.Context, sql string, args ...any) error {
	tag, err := j.s.db.Pool.Exec(ctx, sql, args...)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return writeError(err)
}
