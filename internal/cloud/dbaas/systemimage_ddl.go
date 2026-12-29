package dbaas

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// IndexName is the only input taken from the confirmation. Name is PostgreSQL's
// quoted, schema-qualified spelling; neither field is ever parsed as SQL.
type IndexName struct {
	Database string `json:"database"`
	Name     string `json:"name"`
}

type indexPreview struct {
	IndexName
	Table  string `json:"table"`
	Reason string `json:"reason"`
	Size   int64  `json:"size"`
	NoRows bool   `json:"noRows,omitempty"`
}

// imageIndex comes from systemimage_index.sql, not the client. pg_get_indexdef
// includes WITH options but not comments, statistics targets or tablespaces.
type imageIndex struct {
	indexPreview
	Schema, Relation, Definition, Owner string
	OID, DBOID, TableOID                uint32
	Eligible, Valid, Building           bool
	Options                             []string
	Statistics                          []int
	Comment                             *string

	// OID starts with the original. Image records where the name was cleared, then where the new OID was verified.
	Image   string
	Done    bool
	Dropped bool   // or possibly dropped
	Failure string // why it is not there
	End     string // why the job tries it no more
}

const (
	indexGone    = "not rebuilt"
	indexLeftOut = "left out"
)

// indexError is a reason the page may show. With gone the index cannot come back: no further try can change that.
type indexError struct {
	reason string
	gone   bool
}

func (e *indexError) Error() string { return e.reason }

var (
	errTableGone = &indexError{"its table is gone, renamed or another one now. If an index of this name is there from before the update, run REINDEX INDEX on it", true}
	errNameTaken = &indexError{"the name belongs to something else now, or the index was changed. If that is an index from before the update, run REINDEX INDEX on it", true}
)

// Do not expose a function's error text (or a connection string) on the page.
func indexFailure(err error) *indexError {
	var known *indexError
	if errors.As(err, &known) {
		return known
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return &indexError{reason: "could not reach the database or confirm the result"}
	}
	switch pg.Code {
	case "3D000":
		return &indexError{"its logical database is gone", true}
	case "42703":
		if pg.Where == "" { // not inside a function, which the customer can repair
			return &indexError{"a column it uses is gone", true}
		}
	case "53100":
		return &indexError{reason: "the disk is full"}
	case "55P03", "57014":
		return &indexError{reason: "the operation timed out"}
	case "42883":
		return &indexError{reason: "a function or operator is missing"}
	case "42501":
		return &indexError{reason: "permission denied"}
	}
	return &indexError{reason: serverError(err)}
}

// runningImage requires a complete rollout. The server, not the portal, supplies the restore clock and collation versions.
func (s *Service) runningImage(ctx context.Context, app map[string]any, projectID, dbID string) (image string, at time.Time, err error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	pods, err := s.api.ListPods(ctx, digStr(app, "spec", "destination", "namespace"), "")
	if err != nil {
		return "", at, err
	}
	_, primary, all := systemImageState(app, pods)
	if !all {
		return "", at, errors.New("not all instances run the requested image")
	}
	info, roots, err := s.imageAccess(ctx, projectID, dbID)
	if err != nil {
		return "", at, err
	}
	conn, err := imageConnection(ctx, info, roots, dbID+"-rw", "postgres", false)
	if err != nil {
		return "", at, err
	}
	defer conn.Close(ctx)
	server, at, err := serverImage(ctx, conn)
	return primary + " " + server, at, err
}

func serverImage(ctx context.Context, conn *pgx.Conn) (server string, at time.Time, err error) {
	err = conn.QueryRow(ctx, `SELECT concat_ws(' ', version(), 'collations', (SELECT string_agg(DISTINCT pg_collation_actual_version(oid), ',')
		FROM pg_collation WHERE oid < 16384 AND collname IN ('und-x-icu', 'en_US.utf8'))), clock_timestamp()`).Scan(&server, &at)
	return server, at, err
}

// Evaluate the predicate itself, then the expressions on matching rows. Prefer the partial index to scanning the table:
// all its rows might be at the far end. Never invent a row of nulls for a function that may not accept them.
func tryIndex(ctx context.Context, conn *pgx.Conn, ix *imageIndex) error {
	var predicate, expressions string
	if err := conn.QueryRow(ctx, `SELECT format('SELECT pg_column_size(ROW(%1$s)) FROM ONLY %3$s LIMIT 100', pred, exprs, $2::text),
			format('SELECT pg_column_size(ROW(%2$s)) FROM ONLY %3$s WHERE %1$s LIMIT 100', pred, exprs, $2::text)
		FROM (SELECT coalesce('('||pg_get_expr(indpred, indrelid)||')', 'true') AS pred, coalesce(pg_get_expr(indexprs, indrelid), 'NULL') AS exprs
			FROM pg_index WHERE indexrelid = $1) i`, ix.OID, ix.Table).Scan(&predicate, &expressions); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if err := conn.PgConn().ExecParams(ctx, predicate, nil, nil, nil, nil).Read().Err; err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
			return err
		}
		result := conn.PgConn().ExecParams(ctx, expressions, nil, nil, nil, nil).Read()
		ix.NoRows = len(result.Rows) == 0
		return result.Err
	})
}

// The steps of changeIndex. Each can run twice.
const (
	dropOriginal = iota // the index the customer agreed to
	clearIndex          // what might be there from another image
	dropInvalid         // leave out an index without removing a valid repair
	buildIndex          // create or verify a build on this image
)

// changeIndex is one restartable external step on the running image. Use one extended-protocol statement at a time:
// concurrent DDL cannot run in a transaction or a multi-command string.
func (s *Service) changeIndex(ctx context.Context, projectID, dbID string, ix *imageIndex, image string, step int, analyze bool) error {
	ctx, cancel := context.WithTimeout(ctx, 31*time.Minute)
	defer cancel()
	info, roots, err := s.imageAccess(ctx, projectID, dbID)
	if err != nil {
		return err
	}
	conn, err := imageConnection(ctx, info, roots, dbID+"-rw", ix.Database, true)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if server, _, err := serverImage(ctx, conn); err != nil {
		return err
	} else if !strings.HasSuffix(image, " "+server) {
		return &indexError{reason: "the image has changed meanwhile"}
	}
	var sameTable bool
	err = conn.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_class c JOIN pg_namespace n ON c.relnamespace=n.oid, pg_database d
		WHERE d.datname=current_database() AND d.oid=$1 AND c.oid=$2 AND pg_get_userbyid(c.relowner)=$4 AND current_user=$4
		AND format('%I.%I', n.nspname, c.relname)=$3)`, ix.DBOID, ix.TableOID, ix.Table, ix.Owner).Scan(&sameTable)
	if err != nil {
		return err
	}
	if !sameTable {
		return errTableGone
	}
	name := pgx.Identifier{ix.Schema, ix.Relation}.Sanitize()
	exec := func(sql string) error { return conn.PgConn().ExecParams(ctx, sql, nil, nil, nil, nil).Read().Err }
	read := func() (*imageIndex, error) {
		var live imageIndex
		err := conn.QueryRow(ctx, `SELECT to_jsonb(ix) FROM (`+indexSQL+`) ix WHERE ix.schema=$1 AND ix.relation=$2`, ix.Schema, ix.Relation).Scan(&live)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if live.Building {
			return nil, &indexError{reason: "another session is building it"}
		}
		if !live.Eligible || live.TableOID != ix.TableOID || live.Definition != ix.Definition || !slices.Equal(live.Options, ix.Options) {
			return nil, errNameTaken
		}
		return &live, nil
	}
	// A rename does not change the OID. Clear that index too, but never a constraint or an index on another table.
	if step == clearIndex && ix.OID != 0 {
		var other imageIndex
		err := conn.QueryRow(ctx, `SELECT to_jsonb(ix) FROM (`+indexSQL+`) ix WHERE ix.oid=$1 AND ix.name<>$2`, ix.OID, ix.Name).Scan(&other)
		if err == nil {
			if other.Building {
				return &indexError{reason: "another session is building it"}
			}
			if !other.Eligible || other.TableOID != ix.TableOID {
				return errNameTaken
			}
			if err := exec("DROP INDEX CONCURRENTLY " + pgx.Identifier{other.Schema, other.Relation}.Sanitize()); err != nil {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	live, err := read()
	if err != nil {
		return err
	}
	if step == dropOriginal {
		if live == nil {
			return nil // lost DROP reply
		}
		if !ix.sameMetadata(live) {
			return errNameTaken
		}
		// An interruption can leave this very index invalid during DROP.
		return exec("DROP INDEX CONCURRENTLY " + name)
	}
	// Once the name was cleared, a matching valid index is already in this image's order, even if made by hand.
	if live != nil && (!live.Valid || step == clearIndex) {
		if err := exec("DROP INDEX CONCURRENTLY " + name); err != nil {
			return err
		}
		live = nil
	}
	if step != buildIndex {
		ix.Image, ix.OID = image, 0
		return nil
	}
	if live == nil {
		def, ok := strings.CutPrefix(ix.Definition, "CREATE INDEX ")
		if !ok {
			return errNameTaken
		}
		if err := exec("CREATE INDEX CONCURRENTLY IF NOT EXISTS " + def); err != nil {
			return err
		}
		if live, err = read(); err != nil {
			return err
		}
		if live == nil {
			return errNameTaken // by a table, a view or a sequence
		}
		if !live.Valid {
			return &indexError{reason: "the new index is not valid"}
		}
	}
	ix.Image, ix.OID = image, live.OID
	for col, target := range ix.Statistics {
		if live.Statistics[col] != target {
			if err := exec(fmt.Sprintf("ALTER INDEX %s ALTER COLUMN %d SET STATISTICS %d", name, col+1, target)); err != nil {
				return err
			}
		}
	}
	if !ix.sameComment(live) {
		var literal string
		if err := conn.QueryRow(ctx, `SELECT quote_nullable($1::text)`, ix.Comment).Scan(&literal); err != nil {
			return err
		}
		if err := exec("COMMENT ON INDEX " + name + " IS " + literal); err != nil {
			return err
		}
	}
	if analyze { // the planner's statistics of an expression went with the index
		if err := exec("ANALYZE " + ix.Table); err != nil {
			return &indexError{reason: "it was created, but ANALYZE of its table failed"}
		}
	}
	if live, err = read(); err != nil {
		return err
	}
	if live == nil || live.OID != ix.OID || !live.Valid || !ix.sameMetadata(live) {
		return &indexError{reason: "the index was changed meanwhile"}
	}
	ix.Done = true
	return nil
}

func (ix imageIndex) sameComment(other *imageIndex) bool {
	return ix.Comment == other.Comment || ix.Comment != nil && other.Comment != nil && *ix.Comment == *other.Comment
}

func (ix imageIndex) sameMetadata(other *imageIndex) bool {
	return ix.sameComment(other) && slices.Equal(ix.Statistics, other.Statistics)
}
