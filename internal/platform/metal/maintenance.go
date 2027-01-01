package metal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A maintenance is the time in which the portal itself works on a machine. The generation fences its port VM on the
// service network, its agent address and its job. Without a lease no project has the machine. With one, the job installs
// it, takes it back, switches it, or gives a lost engine its record again. The row stays held until the work is done or an operator
// releases the machine.
const maintenanceSchema = `
CREATE TABLE IF NOT EXISTS metal_maintenance (
  generation bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  machine_id text NOT NULL REFERENCES metal_machines(id),
  site text NOT NULL, service_id text NOT NULL, address text NOT NULL,
  started_at timestamptz NOT NULL, started_by text NOT NULL, evidence_ref text NOT NULL,
  progress jsonb NOT NULL, work jsonb NOT NULL, port_identity jsonb, ended_at timestamptz,
  CHECK (ended_at IS NULL OR port_identity IS NULL)
);
ALTER TABLE metal_maintenance ADD COLUMN IF NOT EXISTS lease_id text REFERENCES metal_leases(id);
ALTER TABLE metal_maintenance ADD COLUMN IF NOT EXISTS iso_finished_at timestamptz;
ALTER TABLE metal_machines ADD COLUMN IF NOT EXISTS baseline jsonb;
CREATE UNIQUE INDEX IF NOT EXISTS metal_maintenance_machine ON metal_maintenance (machine_id) WHERE ended_at IS NULL;
DROP INDEX IF EXISTS metal_maintenance_address;
CREATE UNIQUE INDEX IF NOT EXISTS metal_maintenance_agent ON metal_maintenance (site,address) WHERE ended_at IS NULL AND address <> '';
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
	PowerAsked  time.Time  `json:"powerAsked,omitzero"`  // the last login check of a new node, which reads its power from the BMC
	PowerReads  int        `json:"powerReads,omitempty"` // repeats of that check in this maintenance
	Port        bool       `json:"port,omitempty"`       // a port VM may exist
	Identified  bool       `json:"identified,omitempty"` // an inspection found the enrolled machine behind this BMC
	Inspected   string     `json:"inspected,omitempty"`  // that inspection, by the engine's clock
	InspectedAt time.Time  `json:"inspectedAt,omitzero"` // and by ours
	BIOS        *biosOrder `json:"bios,omitempty"`       // what the operator asked for, nil = nothing
	ISO         string     `json:"iso,omitempty"`        // the customer's media that is installed instead of an image
	OffRef      string     `json:"offRef,omitempty"`     // the BMC said off, after a request of ours
	WireRef     string     `json:"wireRef,omitempty"`    // the last wire that was closed or opened, and read back
	Machine     bool       `json:"machine,omitempty"`    // the installed system used its address on the wire
	Gateway     bool       `json:"gateway,omitempty"`    // and its gateway answered it
	// Baseline is the machine's boot mode, secure boot state and firmware versions, as read after the erase.
	Baseline map[string]string `json:"baseline,omitempty"`

	InstallerStarted time.Time `json:"installerStarted,omitzero"` // when the host's one installer boot was requested
	OffSince         time.Time `json:"offSince,omitzero"`         // first observation of the installer powered off
}

type Maintenance struct {
	MachineID   string     `json:"machine_id"`
	LeaseID     string     `json:"lease_id,omitempty"` // of the rental that is installed or taken back
	Generation  int64      `json:"generation"`
	Address     string     `json:"agent_address"`
	StartedAt   time.Time  `json:"started_at"`
	StartedBy   string     `json:"started_by"`
	EvidenceRef string     `json:"evidence_ref,omitempty"` // of the operator's request that started it
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	Progress
	work maintenanceWork
	port bool
}

const maintenances = `SELECT machine_id,coalesce(lease_id,''),generation,address,started_at,started_by,evidence_ref,ended_at,progress,work,port_identity IS NOT NULL FROM metal_maintenance`

func scanMaintenance(row row) (m Maintenance, err error) {
	err = row.Scan(&m.MachineID, &m.LeaseID, &m.Generation, &m.Address, &m.StartedAt, &m.StartedBy, &m.EvidenceRef, &m.EndedAt, &m.Progress, &m.work, &m.port)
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
		} else if mc.StockState != StockAvailable { // stock may go through every step again: the engine may have lost its record
			if err := releasable(ctx, tx, mc, held); err != nil {
				return err
			}
		}
		// The engine's record gets this UUID. It is saved before the first request, so a repeat never makes a second record.
		if _, err := tx.Exec(ctx, `UPDATE metal_machines SET stock_state=$2,stock_reason='',node_uuid=$3 WHERE id=$1`, id, StockPreparing, cmp.Or(mc.NodeUUID, uuid.NewString())); err != nil {
			return err
		}
		m, err = s.hold(ctx, tx, jobs, w, net, Maintenance{MachineID: id, EvidenceRef: evidence, StartedBy: actor, Progress: Progress{Step: stepEnroll}})
		created = err == nil
		return err
	})
	if err != nil {
		return Maintenance{}, false, writeError(err)
	}
	return m, created, nil
}

// hold ends what is left of an older maintenance, takes an agent address and queues the job. A power request needs no
// address: it must not wait for one. The caller has locked the machine and, for a rental, its project and lease before it.
func (s *Store) hold(ctx context.Context, tx pgx.Tx, jobs *durablejobs.Store, w Wiring, net ServiceNetwork, m Maintenance) (Maintenance, error) {
	if _, err := tx.Exec(ctx, `UPDATE metal_maintenance SET ended_at=clock_timestamp() WHERE machine_id=$1 AND ended_at IS NULL`, m.MachineID); err != nil {
		return m, err
	}
	address := m.Address
	if !strings.HasPrefix(m.Step, switching) {
		if err := s.db.LockXact(ctx, "metal-agent-address:"+w.Site); err != nil {
			return m, err
		}
		if address == "" {
			var err error
			if address, err = freeAgentAddress(ctx, tx, w.Site, net); err != nil {
				return m, err
			}
		}
	}
	// A leased machine was stock: an inspection has matched it behind this BMC, whose settings were fixed since then.
	m.work.Identified = m.LeaseID != ""
	m.Since = time.Now().UTC()
	m, err := scanMaintenance(tx.QueryRow(ctx, `WITH m AS (INSERT INTO metal_maintenance
(machine_id,lease_id,site,service_id,address,started_at,started_by,evidence_ref,progress,work) VALUES ($1,nullif($2,''),$3,$4,$5,$6,$7,$8,$9,$10) RETURNING *)
SELECT machine_id,coalesce(lease_id,''),generation,address,started_at,started_by,evidence_ref,ended_at,progress,work,false FROM m`,
		m.MachineID, m.LeaseID, w.Site, w.ServiceID, address, m.Since, m.StartedBy, m.EvidenceRef, m.Progress, m.work))
	if err != nil {
		return m, err
	}
	payload, err := json.Marshal(machinePayload{m.MachineID, m.Generation})
	if err == nil {
		_, err = jobs.EnqueueTx(ctx, durablejobs.MetalMachine, machineJobKey(m), payload, 20)
	}
	return m, err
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
	return "", ErrSiteBusy
}

// saveMaintenance runs inside the job's Checkpoint or Complete: a run that lost its lease writes nothing.
func (s *Store) saveMaintenance(ctx context.Context, m Maintenance) error {
	return s.maintenanceExec(ctx, `UPDATE metal_maintenance SET progress=$2,work=$3 WHERE generation=$1 AND ended_at IS NULL`, m.Generation, m.Progress, m.work)
}

// quarantineMaintenance takes the machine out of preparation or of its rental's way. Only an operator's release brings it
// back. The lease stays held.
func (s *Store) quarantineMaintenance(ctx context.Context, m Maintenance) error {
	return s.maintenanceExec(ctx, `UPDATE metal_machines SET stock_state='quarantined',stock_reason=$2 WHERE id=$1 AND stock_state IN ('preparing','leased','cleaning','quarantined')`, m.MachineID, m.Reason)
}

// endMaintenance gives the agent address back. The port VM on the service network must be gone.
func (s *Store) endMaintenance(ctx context.Context, m Maintenance) error {
	return s.maintenanceExec(ctx, `UPDATE metal_maintenance SET ended_at=clock_timestamp() WHERE generation=$1 AND ended_at IS NULL AND port_identity IS NULL`, m.Generation)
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

// CheckMaintenance says that the machine is still in this maintenance, and in nobody's hands or in those of the rental
// that is installed or taken back. Ask before its port opens to the service network.
func (s *Store) CheckMaintenance(ctx context.Context, m Maintenance) error {
	var ok bool
	err := s.db.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_maintenance h JOIN metal_machines m ON m.id=h.machine_id
WHERE h.machine_id=$1 AND h.generation=$2 AND h.ended_at IS NULL AND `+maintained+`
AND h.lease_id IS NOT DISTINCT FROM (SELECT id FROM metal_leases WHERE machine_id=$1 AND `+activeLease+`))`, m.MachineID, m.Generation).Scan(&ok)
	if err == nil && !ok {
		return fmt.Errorf("%w: the machine is no longer in this maintenance", ErrConflict)
	}
	return err
}

// maintained is the stock state of a machine (m) that the maintenance (h) may connect to the service network.
const maintained = `(h.lease_id IS NULL AND m.stock_state='preparing' OR h.lease_id IS NOT NULL AND m.stock_state IN ('leased','cleaning'))`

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
AND m.id=h.machine_id AND `+maintained+` AND m.identity->>'proxmox_node'=$6 AND m.identity->>'data_mac'=$7 AND m.identity->>'wire_vlan'=$8::int::text`,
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
