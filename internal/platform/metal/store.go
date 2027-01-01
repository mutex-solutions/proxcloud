package metal

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

type Store struct {
	db      *pgdoc.DB
	classes map[string]Class // SetClasses
	rental  *Maintainer      // SetMaintainer; nil = no install engine to compare with
	// compared is the marked_at of the fence, in microseconds, when this process last found its mark at the engine.
	compared atomic.Int64
}

func New(db *pgdoc.DB) *Store { return &Store{db: db} }

// Ensure is required even when the operator routes are off: saved holds still
// protect project deletion. DDL is serialized across API replicas.
func (s *Store) Ensure(ctx context.Context) error {
	if err := s.db.C("project").Ensure(ctx); err != nil {
		return err
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockXact(ctx, "schema:metal-a"); err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
CREATE TABLE IF NOT EXISTS metal_machines (
  id text PRIMARY KEY,
  identity jsonb NOT NULL,
  qualification_ref text NOT NULL,
  enrolled_at timestamptz NOT NULL,
  enrolled_by text NOT NULL
);
CREATE TABLE IF NOT EXISTS metal_qualifications (
  site text NOT NULL, node text NOT NULL, record jsonb NOT NULL, PRIMARY KEY (site,node)
);
CREATE TABLE IF NOT EXISTS metal_machine_disks (
  serial text PRIMARY KEY,
  machine_id text NOT NULL REFERENCES metal_machines(id)
);
CREATE TABLE IF NOT EXISTS metal_gpu_inventories (
  machine_id text PRIMARY KEY REFERENCES metal_machines(id),
  card_count integer NOT NULL CHECK (card_count BETWEEN 0 AND 64),
  evidence_ref text NOT NULL UNIQUE,
  receipt jsonb NOT NULL CHECK ((jsonb_typeof(receipt->'data'->'cards')='array' AND card_count=jsonb_array_length(receipt->'data'->'cards')) IS TRUE)
);
CREATE TABLE IF NOT EXISTS metal_gpu_cards (
  serial text PRIMARY KEY, machine_id text NOT NULL REFERENCES metal_gpu_inventories(machine_id)
);
CREATE TABLE IF NOT EXISTS metal_gpu_profiles (
  name text NOT NULL, version integer NOT NULL CHECK (version>0), receipt jsonb NOT NULL, PRIMARY KEY (name,version)
);
CREATE TABLE IF NOT EXISTS metal_gpu_checks (
  evidence_ref text PRIMARY KEY, machine_id text NOT NULL REFERENCES metal_gpu_inventories(machine_id),
  name text NOT NULL, version integer NOT NULL, receipt jsonb NOT NULL, FOREIGN KEY (name,version) REFERENCES metal_gpu_profiles(name,version)
);
CREATE TABLE IF NOT EXISTS metal_leases (
  id text PRIMARY KEY,
  project_id text NOT NULL,
  machine_id text NOT NULL UNIQUE REFERENCES metal_machines(id),
  request_id text NOT NULL,
  approval_ref text NOT NULL,
  generation bigint GENERATED ALWAYS AS IDENTITY,
  revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
  state text NOT NULL CHECK (state IN ('reserved','offline_handover_verified','returning','quarantined','retired')),
  created_at timestamptz NOT NULL,
  created_by text NOT NULL,
  UNIQUE (project_id, request_id)
);
CREATE TABLE IF NOT EXISTS metal_receipts (
  lease_id text NOT NULL REFERENCES metal_leases(id),
  revision bigint NOT NULL,
  evidence_ref text NOT NULL UNIQUE,
  action text NOT NULL,
  state text NOT NULL,
  observation jsonb,
  recorded_at timestamptz NOT NULL,
  recorded_by text NOT NULL,
  PRIMARY KEY (lease_id, revision)
);
ALTER TABLE metal_receipts ADD COLUMN IF NOT EXISTS ironic jsonb;
ALTER TABLE metal_receipts ADD COLUMN IF NOT EXISTS delivery jsonb;
CREATE TABLE IF NOT EXISTS metal_deliveries (
  lease_id text PRIMARY KEY REFERENCES metal_leases(id),
  site text NOT NULL, node_uuid text NOT NULL, instance_uuid text NOT NULL UNIQUE,
  phase text NOT NULL CHECK (phase IN ('awaiting_boot_proof','delivered','return_held','isolated','quarantined','permanently_retired')),
  UNIQUE(site,node_uuid)
);
CREATE TABLE IF NOT EXISTS metal_network_bindings (
  lease_id text PRIMARY KEY REFERENCES metal_leases(id),
  service_id text NOT NULL,
  vnet text NOT NULL,
  binding jsonb NOT NULL
);
ALTER TABLE metal_network_bindings ADD COLUMN IF NOT EXISTS port_identity jsonb;
CREATE UNIQUE INDEX IF NOT EXISTS metal_port_vm ON metal_network_bindings (service_id, (port_identity->>'VMID')) WHERE port_identity IS NOT NULL;
CREATE INDEX IF NOT EXISTS metal_network_provider ON metal_network_bindings (service_id, vnet);
CREATE TABLE IF NOT EXISTS metal_worker_intents (
  id text PRIMARY KEY, lease_id text NOT NULL REFERENCES metal_leases(id), generation bigint NOT NULL,
  project_id text NOT NULL, service_id text NOT NULL, cluster_id text NOT NULL,
  app_uid text NOT NULL, receipt jsonb NOT NULL, cancelled jsonb
);
ALTER TABLE metal_worker_intents
  ADD COLUMN IF NOT EXISTS state text NOT NULL DEFAULT 'planned' CHECK (state IN ('planned','joining','active','leaving','released')),
  ADD COLUMN IF NOT EXISTS node_name text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS node_uid text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS access_until timestamptz,
  ADD COLUMN IF NOT EXISTS endpoint text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS token_id text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS token_until timestamptz,
  ADD COLUMN IF NOT EXISTS token_revoked_at timestamptz,
  ADD COLUMN IF NOT EXISTS csr_uid text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS join_reason text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS detach jsonb;
CREATE UNIQUE INDEX IF NOT EXISTS metal_worker_lease_held ON metal_worker_intents (lease_id) WHERE cancelled IS NULL AND state <> 'released';
CREATE UNIQUE INDEX IF NOT EXISTS metal_worker_cluster_held ON metal_worker_intents (service_id,cluster_id) WHERE cancelled IS NULL AND state <> 'released';
DROP INDEX IF EXISTS metal_worker_lease_open;
DROP INDEX IF EXISTS metal_worker_cluster_open;`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, stockSchema+maintenanceSchema+portSchema+biosSchema+fenceSchema+hostSchema)
		return err
	})
}

type row interface{ Scan(...any) error }

func machine(row row) (m Machine, err error) {
	err = row.Scan(&m.ID, &m.Identity, &m.QualificationRef, &m.EnrolledAt, &m.EnrolledBy, &m.Class, &m.NodeUUID, &m.RootDisk, &m.StockState, &m.StockReason)
	return m, rowError(err)
}

func lease(row row) (l Lease, err error) {
	err = row.Scan(&l.ID, &l.ProjectID, &l.MachineID, &l.RequestID, &l.ApprovalRef, &l.Generation, &l.Revision, &l.State, &l.CreatedAt, &l.CreatedBy, &l.Mode, &l.rentalOrder)
	return l, rowError(err)
}

func receipt(row row) (r Receipt, err error) {
	err = row.Scan(&r.Revision, &r.State, &r.Action, &r.EvidenceRef, &r.Observation, &r.RecordedAt, &r.RecordedBy, &r.Ironic, &r.Delivery)
	return r, rowError(err)
}

const machines = `SELECT id, identity, qualification_ref, enrolled_at, enrolled_by, class, node_uuid, root_disk, stock_state, stock_reason FROM metal_machines`
const leaseColumns = `id, project_id, machine_id, request_id, approval_ref, generation, revision, assignment_state, created_at, created_by, assignment_mode, rental_order`
const leases = `SELECT ` + leaseColumns + ` FROM metal_leases`
const receiptColumns = `revision, state, action, evidence_ref, observation, recorded_at, recorded_by, ironic, delivery`
const receipts = `SELECT ` + receiptColumns + ` FROM metal_receipts`

func rowError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func writeError(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return ErrConflict
	}
	return err
}

func (s *Store) Enroll(ctx context.Context, in Enrollment, actor string) (Machine, error) {
	var err error
	in.Identity, err = in.Identity.canonical()
	if err != nil || !validID(in.QualificationRef) || actor == "" {
		return Machine{}, ErrInvalid
	}
	m := Machine{ID: pgdoc.NewID(), Enrollment: in, EnrolledAt: time.Now().UTC(), EnrolledBy: actor, StockState: StockEnrolled}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO metal_machines (id, identity, qualification_ref, enrolled_at, enrolled_by) VALUES ($1,$2,$3,$4,$5)`,
			m.ID, in.Identity, in.QualificationRef, m.EnrolledAt, actor); err != nil {
			return err
		}
		return s.claimDisks(ctx, tx, m.ID, in.Identity.DiskSerials)
	})
	if err != nil {
		return Machine{}, writeError(err)
	}
	return m, nil
}

// claimDisks records the disks of a machine with their literal serials. Two serials that differ only in case or padding are
// one disk, as in diskSerialKey. The lock and not a unique index keeps that: an index would stop the start of a portal whose
// older rows have such a pair.
func (s *Store) claimDisks(ctx context.Context, tx pgx.Tx, id string, serials []string) error {
	if err := s.db.LockXact(ctx, "metal-disk-serials"); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT serial FROM metal_machine_disks WHERE machine_id<>$1`, id)
	if err != nil {
		return err
	}
	held, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	taken := make(map[string]bool, len(held))
	for _, serial := range held {
		taken[diskSerialKey(serial)] = true
	}
	for _, serial := range serials {
		if taken[diskSerialKey(serial)] {
			return ErrConflict
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO metal_machine_disks (machine_id, serial) SELECT $1, unnest($2::text[])`, id, serials)
	return writeError(err)
}

// lockProject is also the project deletion write lock. No provider calls run
// while it is held. The project package owns project status changes.
func (s *Store) lockProject(ctx context.Context, id string) (string, error) {
	var p struct {
		Status string `json:"status"`
	}
	found, err := s.db.C("project").GetForUpdate(ctx, id, &p)
	if err != nil {
		return "", err
	}
	if !found {
		return "", ErrNotFound
	}
	return p.Status, nil
}

// BlockingLease returns one active lease for the project, even for quarantined or
// returning machines. A caller making a consequential project status change
// must check under the project row lock in the same transaction as the change.
// A read alone is suitable as a backstop after deletion is already committed.
func (s *Store) BlockingLease(ctx context.Context, projectID string) (string, error) {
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
	err := q.QueryRow(ctx, `SELECT id FROM metal_leases WHERE project_id=$1 AND `+activeLease+` ORDER BY id LIMIT 1`, projectID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Reserve takes one project's one Stage A seat and the machine's only ever
// assignment. A retry of the same request returns its original lease (including
// its current state). Two independent projects contend on the DB constraint.
func (s *Store) Reserve(ctx context.Context, in Reservation, actor string) (Lease, bool, error) {
	if !validID(in.ProjectID) || !validID(in.MachineID) || !validID(in.RequestID) || !validID(in.ApprovalRef) || actor == "" {
		return Lease{}, false, ErrInvalid
	}
	var l Lease
	var created bool
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		status, err := s.lockProject(ctx, in.ProjectID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err = lease(tx.QueryRow(ctx, leases+` WHERE project_id=$1 AND request_id=$2`, in.ProjectID, in.RequestID))
		if err == nil {
			if l.Mode != Dedicated || l.Reservation != in {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if status != "ENABLED" {
			return fmt.Errorf("%w: project is not enabled", ErrConflict)
		}
		m, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1 AND `+notHost+` FOR UPDATE`, in.MachineID))
		if err != nil {
			return err
		}
		if m.StockState != StockEnrolled || m.Class != "" {
			return ErrConflict
		}
		var count int
		err = tx.QueryRow(ctx, `SELECT card_count FROM metal_gpu_inventories WHERE machine_id=$1`, in.MachineID).Scan(&count)
		if err := allowStageAReservation(count, err); err != nil {
			return err
		}
		l, err = lease(tx.QueryRow(ctx, `INSERT INTO metal_leases (id, project_id, machine_id, request_id, approval_ref, assignment_state, created_at, created_by)
VALUES ($1,$2,$3,$4,$5,'reserved',$6,$7)
RETURNING `+leaseColumns,
			pgdoc.NewID(), in.ProjectID, in.MachineID, in.RequestID, in.ApprovalRef, time.Now().UTC(), actor))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE metal_machines SET stock_state=$2 WHERE id=$1`, m.ID, StockLeased)
		created = err == nil
		return err
	})
	if err != nil {
		return Lease{}, false, writeError(err)
	}
	return l, created, nil
}

// Advance fences action, project, generation and expected revision, then saves
// the immutable receipt and state change together. An exact command replay
// returns its receipt without reapplying the change, even after later actions.
func (s *Store) Advance(ctx context.Context, id string, in Transition, actor string) (Receipt, bool, error) {
	if !validID(id) || !validID(in.ProjectID) || !validID(in.EvidenceRef) || in.Generation <= 0 || in.Revision <= 0 || actor == "" {
		return Receipt{}, false, ErrInvalid
	}
	switch in.Action {
	case VerifyHandover, Retire:
		if in.Observation != nil {
			obs := *in.Observation
			var err error
			obs.Identity, err = obs.Identity.canonical()
			if err != nil || in.Action == VerifyHandover && len(obs.SanitizationRefs) != 0 || len(obs.SanitizationRefs) > 64 {
				return Receipt{}, false, ErrInvalid
			}
			if len(obs.SanitizationRefs) == 0 {
				obs.SanitizationRefs = nil
			}
			in.Observation = &obs
		}
	case BeginReturn, Quarantine:
		if in.Observation != nil {
			return Receipt{}, false, ErrInvalid
		}
	default:
		return Receipt{}, false, ErrInvalid
	}
	var out Receipt
	var applied bool
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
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
		if l.Mode != Dedicated || l.Generation != in.Generation {
			return ErrConflict
		}
		if in.Revision < l.Revision {
			out, err = receipt(tx.QueryRow(ctx, receipts+` WHERE lease_id=$1 AND revision=$2`, id, in.Revision+1))
			if errors.Is(err, ErrNotFound) || err == nil && (out.Action != in.Action || out.EvidenceRef != in.EvidenceRef || !reflect.DeepEqual(out.Observation, in.Observation)) {
				return ErrConflict
			}
			return err
		}
		if in.Revision != l.Revision || in.Action == VerifyHandover && status != "ENABLED" {
			return ErrConflict
		}
		if err := beforeDelivery(ctx, tx, id); err != nil {
			return err
		}
		m, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1`, l.MachineID))
		if err != nil {
			return err
		}
		state, err := decide(l.State, in, m.Identity)
		if err != nil {
			return err
		}
		if state == Retired {
			if err := s.retireDedicated(ctx, tx, l); err != nil {
				return err
			}
		}
		out, err = receipt(tx.QueryRow(ctx, `INSERT INTO metal_receipts (lease_id, revision, state, action, evidence_ref, observation, recorded_at, recorded_by)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
RETURNING `+receiptColumns,
			id, l.Revision+1, state, in.Action, in.EvidenceRef, in.Observation, time.Now().UTC(), actor))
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

func (s *Store) Machines(ctx context.Context, marker string, limit int) ([]Machine, error) {
	rows, err := s.db.Pool.Query(ctx, machines+` WHERE `+notHost+` AND id >= $1 ORDER BY id LIMIT $2`, marker, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Machine, error) { return machine(row) })
}

func (s *Store) Leases(ctx context.Context, marker string, limit int) ([]Lease, error) {
	rows, err := s.db.Pool.Query(ctx, leases+` WHERE id >= $1 ORDER BY id LIMIT $2`, marker, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Lease, error) { return lease(row) })
}

func (s *Store) Lease(ctx context.Context, id string) (Lease, error) {
	return lease(s.db.Pool.QueryRow(ctx, leases+` WHERE id=$1`, id))
}

func (s *Store) Machine(ctx context.Context, id string) (Machine, error) {
	return machine(s.db.Pool.QueryRow(ctx, machines+` WHERE id=$1`, id))
}

func (s *Store) Receipts(ctx context.Context, id string, marker int64, limit int) ([]Receipt, error) {
	if _, err := s.Lease(ctx, id); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool.Query(ctx, receipts+` WHERE lease_id=$1 AND revision >= $2 ORDER BY revision LIMIT $3`, id, marker, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Receipt, error) { return receipt(row) })
}
