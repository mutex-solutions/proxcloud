package cloud

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ServerUse is what one running server used when the state sampler last read it, for the project scrape only: no charge
// reads it. UUID is the VM's own, so that the figures of a VM never show on the row of another that got its number.
type ServerUse struct {
	ServiceID, ExternalID, UUID, ProjectID string
	At                                     time.Time
	CPU                                    float64 // share of all its vCPUs, 0 to 1
	VCPUs                                  float64
	Mem, MaxMem                            int64 // bytes
	Uptime                                 int64 // seconds
}

// EnsureServerUse makes the table of the last samples. It is unlogged: after a crash or a failover it is empty until the
// next pass. It has no foreign keys: their checks would lock project and resource rows that the charge needs.
func (r *Repo) EnsureServerUse(ctx context.Context) error {
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, "serverUse:schema"); err != nil {
			return err
		}
		tx, err := r.db.Tx(tc)
		if err != nil {
			return err
		}
		_, err = tx.Exec(tc, `CREATE UNLOGGED TABLE IF NOT EXISTS server_use (
			service_id text, external_id text, uuid text NOT NULL, project_id text NOT NULL, at timestamptz NOT NULL,
			cpu double precision, vcpus double precision, mem bigint, maxmem bigint, uptime bigint,
			PRIMARY KEY (service_id, external_id))`)
		if err != nil {
			return err
		}
		if ours, err := lockServerUse(tc, tx); err != nil {
			return err
		} else if !ours {
			return errNotServerUse
		}
		_, err = tx.Exec(tc, `CREATE INDEX IF NOT EXISTS server_use_project ON server_use (project_id)`)
		return err
	})
}

var errNotServerUse = errors.New("server_use is not the table of the portal, or there is none")

// serverUseIsOurs is true when server_use is the table EnsureServerUse makes: unlogged, in the schema the portal writes to,
// with these columns and this key. Anything else of that name is somebody's data.
const serverUseIsOurs = `SELECT EXISTS (SELECT FROM pg_class c
	WHERE c.oid = to_regclass('server_use') AND c.relnamespace = to_regnamespace(quote_ident(current_schema()))
	AND c.relkind = 'r' AND c.relpersistence = 'u'
	AND (SELECT string_agg(attname || ' ' || format_type(atttypid, atttypmod), ', ' ORDER BY attnum) FROM pg_attribute
		WHERE attrelid = c.oid AND attnum > 0 AND NOT attisdropped) = 'service_id text, external_id text, uuid text, project_id text, '
		|| 'at timestamp with time zone, cpu double precision, vcpus double precision, mem bigint, maxmem bigint, uptime bigint'
	AND (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = c.oid AND contype = 'p') = 'PRIMARY KEY (service_id, external_id)')`

// lockServerUse reports whether server_use is the portal's own table. If so it stays that until the transaction ends: the
// lock keeps out whoever would rename, change or drop it. The first look spares a table of somebody else the lock; the
// second one counts, because the name can go to another table while the lock is waited for.
func lockServerUse(ctx context.Context, tx pgx.Tx) (ours bool, err error) {
	if err := tx.QueryRow(ctx, serverUseIsOurs).Scan(&ours); err != nil || !ours {
		return false, err
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE server_use IN ROW EXCLUSIVE MODE`); err != nil {
		return false, err
	}
	err = tx.QueryRow(ctx, serverUseIsOurs).Scan(&ours)
	return ours, err
}

// SaveServerUse stores the samples of one pass. It waits at most a second for a lock and never replaces a newer sample.
func (r *Repo) SaveServerUse(ctx context.Context, rows []ServerUse) error {
	n := len(rows)
	service, external, uuid, project := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	at, cpu, vcpus := make([]time.Time, n), make([]float64, n), make([]float64, n)
	mem, maxmem, uptime := make([]int64, n), make([]int64, n), make([]int64, n)
	for i, u := range rows {
		service[i], external[i], uuid[i], project[i], at[i] = u.ServiceID, u.ExternalID, u.UUID, u.ProjectID, u.At
		cpu[i], vcpus[i], mem[i], maxmem[i], uptime[i] = u.CPU, u.VCPUs, u.Mem, u.MaxMem, u.Uptime
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		tx, err := r.db.Tx(tc)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(tc, `SET LOCAL lock_timeout = '1s'`); err != nil {
			return err
		}
		if ours, err := lockServerUse(tc, tx); err != nil {
			return err
		} else if !ours {
			return errNotServerUse
		}
		if _, err := tx.Exec(tc, `INSERT INTO server_use (service_id, external_id, uuid, project_id, at, cpu, vcpus, mem, maxmem, uptime)
			SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::timestamptz[], $6::float8[], $7::float8[], $8::bigint[], $9::bigint[], $10::bigint[])
			AS s(service_id, external_id, uuid, project_id, at, cpu, vcpus, mem, maxmem, uptime) ORDER BY service_id, external_id
			ON CONFLICT (service_id, external_id) DO UPDATE SET uuid = excluded.uuid, project_id = excluded.project_id, at = excluded.at,
			cpu = excluded.cpu, vcpus = excluded.vcpus, mem = excluded.mem, maxmem = excluded.maxmem, uptime = excluded.uptime
			WHERE excluded.at > server_use.at`, service, external, uuid, project, at, cpu, vcpus, mem, maxmem, uptime); err != nil {
			return err
		}
		// This is also what removes the rows of a deleted project, whose servers no pass samples any more: the deletion of
		// a project has no step for them. A row from a clock that ran ahead would refuse every later sample, so it goes too.
		_, err = tx.Exec(tc, `DELETE FROM server_use WHERE at NOT BETWEEN now() - interval '10 minutes' AND now() + interval '10 minutes'`)
		return err
	})
}

// ServerUseOf reads the samples of these servers of a project that are not older than 5 minutes. It answers at most one for
// each row it is given, however many samples the project has. From a table that is not the portal's own it answers none: the
// query holds its lock on the table when it looks at that.
func (r *Repo) ServerUseOf(ctx context.Context, projectID string, servers []CloudResource) ([]ServerUse, error) {
	var service, external []string
	for i := range servers {
		if servers[i].Type == TypeServer {
			service, external = append(service, servers[i].ServiceID), append(external, servers[i].ExternalID)
		}
	}
	if len(service) == 0 {
		return nil, nil
	}
	rows, err := r.db.Pool.Query(ctx, `SELECT service_id, external_id, uuid, project_id, at, cpu, vcpus, mem, maxmem, uptime
		FROM server_use WHERE project_id = $1 AND at >= now() - interval '5 minutes'
		AND (service_id, external_id) IN (SELECT * FROM unnest($2::text[], $3::text[]))
		AND (`+serverUseIsOurs+`)`, projectID, service, external)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ServerUse])
}

// ClearServerUse empties the table on a site whose project metrics were switched off, and makes none on a new site. It
// does not drop it: another replica may still read. Another relation of that name keeps its rows.
func (r *Repo) ClearServerUse(ctx context.Context) error {
	return r.db.WithTx(ctx, func(tc context.Context) error {
		tx, err := r.db.Tx(tc)
		if err != nil {
			return err
		}
		if ours, err := lockServerUse(tc, tx); err != nil || !ours {
			return err
		}
		_, err = tx.Exec(tc, `DELETE FROM server_use`)
		return err
	})
}
