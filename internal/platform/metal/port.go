package metal

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// What is wanted of a port is a decision of an operator or of the ledger. What is seen comes only from a readback.
const (
	PortClosed   = pve.PortClosed
	PortCustomer = pve.PortCustomer
	PortDeleted  = "deleted" // seen only: the port VM is proven gone, so its address may be released

	AttachPort Action = "attach_port"
	DetachPort Action = "detach_port"
	PortFault  Action = "port_fault"
)

// ErrPortRemains is an ErrConflict: everything else allows the retirement, and the port VM must go first.
var ErrPortRemains = fmt.Errorf("%w: delete the Metal port before releasing its address", ErrConflict)

const portSchema = `
CREATE TABLE IF NOT EXISTS metal_ports (
  lease_id text PRIMARY KEY REFERENCES metal_leases(id),
  wanted text NOT NULL CHECK (wanted IN ('closed','customer')),
  seen text NOT NULL DEFAULT 'closed' CHECK (seen IN ('closed','customer','deleted')),
  fault text NOT NULL DEFAULT '',
  check_error text NOT NULL DEFAULT '',
  task text NOT NULL DEFAULT '',
  checked_at timestamptz
);
ALTER TABLE metal_ports ADD COLUMN IF NOT EXISTS suspended text NOT NULL DEFAULT '' CHECK (suspended IN ('','asked','stopped'));`

type PortRequest struct {
	ProjectID   string `json:"project_id"`
	Generation  int64  `json:"generation"`
	Revision    int64  `json:"revision"`
	Action      string `json:"action"` // attach or detach
	EvidenceRef string `json:"evidence_ref"`
}

type Port struct {
	LeaseID    string     `json:"lease_id"`
	Wanted     string     `json:"stage_wanted"`
	Seen       string     `json:"stage_seen"`
	Verified   bool       `json:"verified"`              // the last check confirmed Seen
	Fault      string     `json:"fault,omitempty"`       // why the portal closed the port
	CheckError string     `json:"check_error,omitempty"` // why the last check confirmed nothing
	LastTask   string     `json:"last_task,omitempty"`   // of Proxmox, for this port
	CheckedAt  *time.Time `json:"checked_at,omitempty"`
	Node       string     `json:"node,omitempty"`
	VMID       int        `json:"vmid,omitempty"`
	Revision   int64      `json:"lease_revision"`
	// Reopens: a stop of the port VM alone, as by a restart of its node, is no drift. So for a rental, and for a machine
	// that is bound to a cluster.
	Reopens bool `json:"-"`
	// NetworkDown: a delivered rental of an enabled project whose port is not open, or could not be checked. The rental and its charge go on.
	NetworkDown bool `json:"network_down,omitempty"`
	enabled     bool // the project
}

// Open is what the port must be now: a project that is not enabled keeps a wanted port closed.
func (p Port) Open() bool { return p.Wanted == PortCustomer && p.enabled }

// networkDown is Port.NetworkDown of p (metal_ports), l (metal_leases) and j (project). A port that only waits for its next
// check, as all do behind the restore fence, is not reported as down.
const networkDown = `COALESCE(l.assignment_mode='rental' AND p.wanted='customer' AND j.doc->>'status'='ENABLED' AND NOT (p.seen='customer' AND p.check_error=''),false)`

// reopens is Port.Reopens of l (metal_leases).
const reopens = `(l.assignment_mode='rental' OR EXISTS(SELECT 1 FROM metal_worker_intents w WHERE w.lease_id=l.id AND w.cancelled IS NULL AND w.state IN ('joining','active','leaving')))`

const ports = `SELECT p.lease_id, p.wanted, p.seen, p.checked_at IS NOT NULL AND p.check_error='', p.fault, p.check_error, p.task, p.checked_at,
COALESCE(b.port_identity->>'Node',''), COALESCE((b.port_identity->>'VMID')::int,0), l.revision, ` + reopens + `, ` + networkDown + `, COALESCE(j.doc->>'status','')='ENABLED'
FROM metal_ports p JOIN metal_leases l ON l.id=p.lease_id JOIN metal_network_bindings b ON b.lease_id=p.lease_id
LEFT JOIN project j ON j.id=l.project_id WHERE p.lease_id=$1`

func scanPort(row row) (p Port, err error) {
	err = row.Scan(&p.LeaseID, &p.Wanted, &p.Seen, &p.Verified, &p.Fault, &p.CheckError, &p.LastTask, &p.CheckedAt, &p.Node, &p.VMID, &p.Revision, &p.Reopens, &p.NetworkDown, &p.enabled)
	return p, rowError(err)
}

func (s *Store) Port(ctx context.Context, leaseID string) (Port, error) {
	return scanPort(s.db.Pool.QueryRow(ctx, ports, leaseID))
}

// PortLeases are the leases whose port a pass must look at, whether or not the routes are on.
func (s *Store) PortLeases(ctx context.Context) ([]string, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT lease_id FROM metal_ports WHERE seen <> 'deleted' ORDER BY lease_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ChangePort records what an operator wants. It proves nothing about the port: the next pass acts and reads back.
func (s *Store) ChangePort(ctx context.Context, id string, in PortRequest, actor string) (Port, bool, error) {
	action := map[string]Action{"attach": AttachPort, "detach": DetachPort}[in.Action]
	if action == "" || !validID(id) || !validID(in.ProjectID) || !validID(in.EvidenceRef) || in.Generation <= 0 || in.Revision <= 0 || actor == "" {
		return Port{}, false, ErrInvalid
	}
	var out Port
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
			r, err := receipt(tx.QueryRow(ctx, receipts+` WHERE lease_id=$1 AND revision=$2`, id, in.Revision+1))
			if errors.Is(err, ErrNotFound) || err == nil && (r.Action != action || r.EvidenceRef != in.EvidenceRef) {
				return ErrConflict
			}
			if err != nil {
				return err
			}
			out, err = scanPort(tx.QueryRow(ctx, ports, id))
			return err
		}
		if in.Revision != l.Revision {
			return ErrConflict
		}
		wanted := PortClosed
		if action == AttachPort {
			wanted = PortCustomer
			if err := attachable(ctx, tx, l, status); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO metal_ports (lease_id,wanted) VALUES ($1,'closed') ON CONFLICT DO NOTHING`, id); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE metal_ports SET wanted=$2,fault='',check_error='',checked_at=NULL WHERE lease_id=$1 AND seen <> 'deleted'`, id, wanted)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("%w: the lease has no port", ErrConflict)
		}
		if err := recordPort(ctx, tx, l, l.State, action, in.EvidenceRef, nil, actor); err != nil {
			return err
		}
		out, err = scanPort(tx.QueryRow(ctx, ports, id))
		applied = err == nil
		return err
	})
	if err != nil {
		return Port{}, false, writeError(err)
	}
	return out, applied, nil
}

// attachable: an operator opens only a machine whose offline handover was verified and that is not delivered yet.
func attachable(ctx context.Context, tx pgx.Tx, l Lease, status string) error {
	if status != "ENABLED" {
		return fmt.Errorf("%w: project is not enabled", ErrConflict)
	}
	if l.State != HandoverVerified {
		return fmt.Errorf("%w: the offline handover of this lease is not verified", ErrConflict)
	}
	b, err := scanBinding(tx.QueryRow(ctx, `SELECT binding FROM metal_network_bindings WHERE lease_id=$1`, l.ID))
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: the lease holds no private address", ErrConflict)
	}
	if err != nil {
		return err
	}
	if b.ProjectID != l.ProjectID || b.Generation != l.Generation {
		return ErrConflict
	}
	phase, err := deliveryPhase(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	if phase != "" && phase != AwaitingBoot {
		return fmt.Errorf("%w: a delivered machine cannot be attached again", ErrConflict)
	}
	return nil
}

func deliveryPhase(ctx context.Context, tx pgx.Tx, id string) (phase DeliveryPhase, err error) {
	err = tx.QueryRow(ctx, `SELECT phase FROM metal_deliveries WHERE lease_id=$1`, id).Scan(&phase)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return phase, err
}

func recordPort(ctx context.Context, tx pgx.Tx, l Lease, state State, action Action, ref string, delivery *DeliveryEvidence, actor string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO metal_receipts (lease_id,revision,state,action,evidence_ref,delivery,recorded_at,recorded_by) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		l.ID, l.Revision+1, state, action, ref, delivery, time.Now().UTC(), actor); err != nil {
		return err
	}
	return saveLease(ctx, tx, l.ID, state, l.Revision+1)
}

// saveLease writes the state of a lease. One that is no longer ready for its customer wants its port closed in the same
// commit. The port counts as unchecked from then on: a pass that began before may be opening it at this moment.
func saveLease(ctx context.Context, tx pgx.Tx, id string, state State, revision int64) error {
	if state != HandoverVerified {
		if _, err := tx.Exec(ctx, `UPDATE metal_ports SET wanted='closed',checked_at=NULL WHERE lease_id=$1 AND wanted <> 'closed'`, id); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE metal_leases SET assignment_state=$2,revision=$3 WHERE id=$1`, id, state, revision)
	return err
}

// PortCheck is the result of one pass. Drift: the port was not as the pass before had left it.
type PortCheck struct {
	Seen, Fault, Error, Task string
	Drift                    bool
}

// SavePort records a pass. Drift closes the port for good, quarantines the lease and ends the charge of a rental in the
// same commit: a month that begins before the next sweep would be charged in full. It needs no rental job for that, as the
// ports are watched without one too. The answer is the port as it is wanted now, which may have changed while the pass ran.
func (s *Store) SavePort(ctx context.Context, id string, c PortCheck) (Port, error) {
	l, err := s.Lease(ctx, id)
	if err != nil {
		return Port{}, err
	}
	var out Port
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := s.lockProject(ctx, l.ProjectID); err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE metal_ports SET seen=$2,fault=$3,check_error=$4,task=COALESCE(NULLIF($5,''),task),checked_at=$6,
wanted=CASE WHEN $7 THEN 'closed' ELSE wanted END WHERE lease_id=$1`, id, c.Seen, c.Fault, c.Error, c.Task, time.Now().UTC(), c.Drift); err != nil {
			return err
		}
		if c.Drift {
			if err := quarantinePort(ctx, tx, l); err != nil {
				return err
			}
			if l.Mode == Rental {
				if err := s.endCharge(ctx, id, CloudRows{Cloud: cloud.NewRepo(s.db)}); err != nil {
					return err
				}
			}
		}
		out, err = scanPort(tx.QueryRow(ctx, ports, id))
		return err
	})
	if err != nil {
		return Port{}, writeError(err)
	}
	return out, nil
}

// quarantinePort is a drift report by the portal itself: like the operator's, it may take back a proof of isolation but
// never releases anything.
func quarantinePort(ctx context.Context, tx pgx.Tx, l Lease) error {
	phase, err := deliveryPhase(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	var evidence *DeliveryEvidence
	next := phase
	if phase != "" {
		if next, err = nextDelivery(phase, l.State, ReportDrift); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT delivery FROM metal_receipts WHERE lease_id=$1 AND delivery IS NOT NULL ORDER BY revision DESC LIMIT 1`, l.ID).Scan(&evidence); err != nil {
			return err
		}
	}
	if l.State == Quarantined && next == phase {
		return nil
	}
	ref := fmt.Sprintf("%s/%s/%d", PortFault, l.ID, l.Revision+1)
	if evidence != nil {
		evidence.Step, evidence.Proof, evidence.EvidenceRef, evidence.Revision = ReportDrift, nil, ref, l.Revision
		evidence.Phase, evidence.Outcome = next, string(PortFault)
		if _, err := tx.Exec(ctx, `UPDATE metal_deliveries SET phase=$2 WHERE lease_id=$1`, l.ID, next); err != nil {
			return err
		}
	}
	return recordPort(ctx, tx, l, Quarantined, PortFault, ref, evidence, systemActor)
}

// portClosed refuses while a port of this lease is not confirmed closed. A lease that never had one passes: its wire is
// the operator's.
func portClosed(ctx context.Context, tx pgx.Tx, id string) error {
	var closed bool
	err := tx.QueryRow(ctx, `SELECT wanted='closed' AND seen <> 'customer' AND check_error='' AND checked_at IS NOT NULL FROM metal_ports WHERE lease_id=$1`, id).Scan(&closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil && !closed {
		return fmt.Errorf("%w: the port is not confirmed closed. Detach it, then read the port of the lease", ErrConflict)
	}
	return err
}

// MarkPortDeleted is called only after the port VM and its disks are proven gone.
func (s *Store) MarkPortDeleted(ctx context.Context, id string) error {
	tag, err := s.db.Pool.Exec(ctx, `UPDATE metal_ports SET seen='deleted',check_error='',checked_at=$2 WHERE lease_id=$1 AND wanted='closed'`, id, time.Now().UTC())
	if err == nil && tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return err
}
