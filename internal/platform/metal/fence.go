package metal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
)

// The fence closes when the portal's database or the engine's was restored: from then on the records of one of them are
// old, and no change goes to a machine, a port VM or the engine until an operator has compared and opened it again. The
// ledger still takes returns, and the work that they start, as the work that was under way, waits and goes on after that.
// A new identity and a write-off of a machine are refused: they are decided on the ledger, which can be old.
//
// Two things show a restore. The portal and the engine keep the same mark, a value that the portal replaces all the time:
// after a restore of either side they differ. And the row names the PostgreSQL server that it was written on: another one,
// or another timeline, is a restore or a failover, and where there is an engine its mark tells which. Without an engine
// both close the fence.
const fenceSchema = `
CREATE TABLE IF NOT EXISTS metal_fence (
  one boolean PRIMARY KEY DEFAULT true CHECK (one),
  server text NOT NULL,
  mark text NOT NULL DEFAULT '', next text NOT NULL, marked_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  closed_at timestamptz, reason text NOT NULL DEFAULT '',
  opened_at timestamptz, opened_by text NOT NULL DEFAULT '', evidence_ref text NOT NULL DEFAULT ''
);`

// databaseServer changes with a restore of any kind: another cluster, another timeline or another table.
const databaseServer = `(SELECT system_identifier::text FROM pg_control_system())||'/'||left(pg_walfile_name(pg_current_wal_lsn()),8)||'/'||'metal_fence'::regclass::oid::bigint`

const fenceClosed = "a database was restored, so nothing is changed at machines, ports and the engine. Compare with GET /metal/fence, then open it with POST /metal/fence"

// FenceWork is work that goes on when the fence opens.
type FenceWork struct {
	MachineID string    `json:"machine_id"`
	LeaseID   string    `json:"lease_id,omitempty"`
	Step      string    `json:"step"`
	StartedAt time.Time `json:"started_at"`
}

// FenceReport compares the ledger with what is there now.
type FenceReport struct {
	Closed      bool        `json:"closed"`
	ClosedAt    *time.Time  `json:"closed_at,omitempty"`
	Reason      string      `json:"reason,omitempty"`
	OpenedAt    *time.Time  `json:"opened_at,omitempty"` // the last time
	OpenedBy    string      `json:"opened_by,omitempty"`
	EvidenceRef string      `json:"evidence_ref,omitempty"`
	Engine      []string    `json:"engine_disagreements"` // the fence stays closed while there is one
	Ports       []string    `json:"port_differences"`
	Work        []FenceWork `json:"work"`
}

type fence struct {
	FenceReport
	mark, next string // the engine has one of them: next is on its way there
	same, due  bool   // the row was written on this server; the mark is old enough for another one
	markedAt   time.Time
}

// SetMaintainer names the runner whose engine keeps the mark. Call it before the first job or port pass.
func (s *Store) SetMaintainer(r *Maintainer) { s.rental = r }

// fence reads the row, through the transaction in ctx when there is one: a caller that holds a connection takes no second.
func (s *Store) fence(ctx context.Context) (f fence, err error) {
	read := s.db.Pool.QueryRow
	if tx, err := s.db.Tx(ctx); err == nil {
		read = tx.QueryRow
	}
	for range 2 {
		err = read(ctx, `SELECT closed_at IS NOT NULL,closed_at,reason,opened_at,opened_by,evidence_ref,mark,next,server=`+databaseServer+`,marked_at<clock_timestamp()-interval '1 minute',marked_at FROM metal_fence`).
			Scan(&f.Closed, &f.ClosedAt, &f.Reason, &f.OpenedAt, &f.OpenedBy, &f.EvidenceRef, &f.mark, &f.next, &f.same, &f.due, &f.markedAt)
		if !errors.Is(err, pgx.ErrNoRows) {
			return f, err
		}
		if _, err := s.db.Pool.Exec(ctx, `INSERT INTO metal_fence (server,next) VALUES (`+databaseServer+`,$1) ON CONFLICT DO NOTHING`, uuid.NewString()); err != nil {
			return f, err
		}
	}
	return f, err
}

// admit refuses a new order or power request behind the fence: a customer must not find it carried out days later.
func (s *Store) admit(ctx context.Context) error {
	f, err := s.fence(ctx)
	if err == nil && (f.Closed || !f.same) {
		err = fmt.Errorf("%w: an operator has to compare them after a restore", ErrOnHold)
	}
	return err
}

// Held says why nothing may be changed at a machine, a port VM or the engine now, "" when it may. An error is no
// permission either. A database that was put back on the same server, as from a snapshot of its disk, shows only in the
// marks. So the engine is asked before the first permission of a process, and again when the row is older than the one
// this process compared last. In between, an engine that does not answer holds back nothing here.
func (s *Store) Held(ctx context.Context) (string, error) {
	for range 3 { // another replica can move the mark on at the same moment
		f, err := s.fence(ctx)
		switch {
		case err != nil:
		case f.Closed:
			return fenceClosed, nil
		case s.rental == nil && f.same:
			return "", nil
		case s.rental == nil:
			err = s.closeFence(ctx, f, "The portal's database was restored, or failed over to another server")
		case f.same && s.compared.Load() != 0 && f.markedAt.UnixMicro() >= s.compared.Load():
			return "", nil
		default:
			err = s.compareMark(ctx, s.rental.Engine)
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("the marks of the portal and the engine were not compared yet")
}

// checkFence refuses what an operator must not decide on old records. Ask it outside a transaction: it can ask the engine.
func (s *Store) checkFence(ctx context.Context) error {
	return unread(s.fenceWriteError(ctx))
}

func (s *Store) fenceWriteError(ctx context.Context) error {
	why, err := s.Held(ctx)
	if err == nil && why != "" {
		err = fmt.Errorf("%w: %s", ErrConflict, why)
	}
	return err
}

// compareMark closes the fence when the engine does not have the portal's mark, else it moves the mark on. The new mark is
// saved before it is sent, so an answer that got lost leaves one of the two at the engine.
func (s *Store) compareMark(ctx context.Context, engine *ironic.Client) error {
	f, err := s.fence(ctx)
	if err != nil || f.Closed {
		return err
	}
	seen, err := engine.Mark(ctx)
	if err != nil {
		return err
	}
	now, err := s.fence(ctx)
	if err != nil || now.Closed || now.next != f.next { // another replica has just compared
		return err
	}
	send := true
	switch seen {
	case f.next:
		// Not more often: a request to the engine that is slow must not bring back the mark before the last one.
		if send = f.due; send {
			f.next = uuid.NewString()
		}
		if send || !f.same {
			err := s.db.Pool.QueryRow(ctx, `UPDATE metal_fence SET mark=$1,next=$2,marked_at=CASE WHEN $1=$2 THEN marked_at ELSE clock_timestamp() END,server=`+databaseServer+` WHERE next=$1 AND closed_at IS NULL RETURNING marked_at`, seen, f.next).Scan(&f.markedAt)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	case f.mark:
		if !f.same {
			if _, err := s.db.Pool.Exec(ctx, `UPDATE metal_fence SET server=`+databaseServer+` WHERE next=$1 AND closed_at IS NULL`, f.next); err != nil {
				return err
			}
		}
	case "":
		return s.closeFence(ctx, f, "The engine does not have the portal's mark any more: its database is empty or older")
	default:
		return s.closeFence(ctx, f, "The marks of the engine and the portal differ: the database of one of them was restored, or two portals use this engine")
	}
	s.compared.Store(f.markedAt.UnixMicro())
	if !send {
		return nil
	}
	return engine.SetMark(ctx, f.next)
}

// closeFence also takes back what earlier passes saw of the ports: it can be from before the restore.
func (s *Store) closeFence(ctx context.Context, f fence, reason string) error {
	_, err := s.db.Pool.Exec(ctx, `WITH closed AS (UPDATE metal_fence SET closed_at=clock_timestamp(),reason=$2 WHERE next=$1 AND closed_at IS NULL RETURNING 1)
UPDATE metal_ports SET checked_at=NULL WHERE seen <> 'deleted' AND EXISTS(SELECT 1 FROM closed)`, f.next, reason)
	if err == nil {
		slog.Error("Metal is closed for changes until an operator has compared the records: GET /admin-api/v1/metal/fence", "reason", reason)
	}
	return err
}

// Fence is the report without the ports, which the caller compares. The engine's records are read now.
func (s *Store) Fence(ctx context.Context) (FenceReport, error) {
	out := FenceReport{Engine: []string{}, Ports: []string{}, Work: []FenceWork{}}
	if _, err := s.Held(ctx); err != nil {
		return out, unread(err)
	}
	if r := s.rental; r != nil {
		if err := r.compareRecords(ctx, 0); err != nil {
			return out, unread(err)
		}
		ahead, err := r.aheadOfWork(ctx)
		if err != nil {
			return out, unread(err)
		}
		out.Engine = append(append(out.Engine, r.Disagreements()...), ahead...)
	}
	f, err := s.fence(ctx)
	if err != nil {
		return out, err
	}
	f.Engine, f.Ports = out.Engine, out.Ports
	rows, err := s.db.Pool.Query(ctx, `SELECT machine_id,coalesce(lease_id,''),progress->>'step',started_at FROM metal_maintenance WHERE ended_at IS NULL ORDER BY generation`)
	if err != nil {
		return out, err
	}
	f.Work, err = pgx.AppendRows(out.Work, rows, pgx.RowToStructByPos[FenceWork])
	return f.FenceReport, err
}

func unread(err error) error {
	if engineUnread(err) {
		return fmt.Errorf("%w: the install engine does not answer, so its records cannot be compared", ErrConflict)
	}
	return err
}

func engineUnread(err error) bool {
	return errors.Is(err, ironic.ErrRead) || errors.Is(err, ironic.ErrUncertain) || errors.Is(err, ironic.ErrRefused)
}

// OpenFence lets the changes go on. The engine's records must agree; what differs at the ports is the operator's to judge.
func (s *Store) OpenFence(ctx context.Context, evidence, actor string) (opened bool, err error) {
	if !validID(evidence) || actor == "" {
		return false, ErrInvalid
	}
	f, err := s.fence(ctx)
	if err != nil || !f.Closed {
		return false, err
	}
	r, err := s.Fence(ctx)
	if err != nil {
		return false, err
	}
	if len(r.Engine) > 0 {
		return false, fmt.Errorf("%w: the records of the engine and the portal still disagree. %s", ErrConflict, strings.Join(r.Engine, ". "))
	}
	seen := ""
	if s.rental != nil {
		if seen, err = s.rental.Engine.Mark(ctx); err != nil {
			return false, unread(err)
		}
	}
	tag, err := s.db.Pool.Exec(ctx, `UPDATE metal_fence SET closed_at=NULL,reason='',mark=$2,next=$3,marked_at=clock_timestamp(),server=`+databaseServer+`,
opened_at=clock_timestamp(),opened_by=$4,evidence_ref=$5 WHERE next=$1 AND closed_at IS NOT NULL`, f.next, seen, uuid.NewString(), actor, evidence)
	return err == nil && tag.RowsAffected() == 1, err
}

// aheadOfWork finds an installation that the engine has long ended: the machine runs, and the saved step would switch it
// off. Only a restored portal database has that.
func (r *Maintainer) aheadOfWork(ctx context.Context) ([]string, error) {
	rows, err := r.Store.db.Pool.Query(ctx, maintenances+` WHERE ended_at IS NULL AND site=$1 AND starts_with(progress->>'step',$2)`, r.Wiring.Site, installing)
	if err != nil {
		return nil, err
	}
	work, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Maintenance, error) { return scanMaintenance(row) })
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range work {
		if m.Step == stepInstallBoot || m.Step == stepInstallStart && m.work.Sent != nil {
			continue
		}
		mc, err := r.Store.Machine(ctx, m.MachineID)
		if err != nil {
			return nil, err
		}
		n, err := r.Engine.Record(ctx, mc.NodeUUID)
		if err != nil && !errors.Is(err, ironic.ErrNoRecord) {
			return nil, err
		}
		if n.Provision == "active" && n.Power != isOff {
			out = append(out, "machine "+m.MachineID+": the engine has this rental installed and running, the portal is at "+m.Step)
		}
	}
	return out, nil
}

// PortVMs are the recorded port VMs of a provider, with the lease or the machine that each belongs to.
func (s *Store) PortVMs(ctx context.Context, serviceID string) (map[int]string, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT (port_identity->>'VMID')::int,'lease '||lease_id FROM metal_network_bindings WHERE port_identity IS NOT NULL AND service_id=$1
UNION ALL SELECT (port_identity->>'VMID')::int,'machine '||machine_id FROM metal_maintenance WHERE port_identity IS NOT NULL AND service_id=$1`, serviceID)
	if err != nil {
		return nil, err
	}
	out := map[int]string{}
	var id int
	var of string
	_, err = pgx.ForEachRow(rows, []any{&id, &of}, func() error { out[id] = of; return nil })
	return out, err
}
