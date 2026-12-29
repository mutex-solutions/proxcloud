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

	// Image is the running image (runningImage) on which the job last removed what was there under the name. OID is then
	// the index the job built on it, and Done says that this one was checked. Before the first drop Image and OID are the
	// original's.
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

// runningImage names what decides the order of an index: the image of the primary and, from the server itself, its build
// and collations. asked reports that every instance runs the image the Application asks for.
func (s *Service) runningImage(ctx context.Context, app map[string]any, projectID, dbID string) (image string, asked bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	pods, err := s.api.ListPods(ctx, digStr(app, "spec", "destination", "namespace"), "")
	if err != nil {
		return "", false, err
	}
	old, primary := systemImageState(app, pods)
	if primary == "" {
		return "", false, errors.New("no primary instance runs")
	}
	info, roots, err := s.imageAccess(ctx, projectID, dbID)
	if err != nil {
		return "", false, err
	}
	conn, err := imageConnection(ctx, info, roots, dbID+"-rw", "postgres", false)
	if err != nil {
		return "", false, err
	}
	defer conn.Close(ctx)
	server, err := serverImage(ctx, conn)
	return primary + " " + server, !old, err
}

func serverImage(ctx context.Context, conn *pgx.Conn) (server string, err error) {
	err = conn.QueryRow(ctx, `SELECT concat_ws(' ', version(), 'collations', (SELECT string_agg(DISTINCT pg_collation_actual_version(oid), ',')
		FROM pg_collation WHERE oid < 16384 AND collname IN ('und-x-icu', 'en_US.utf8')))`).Scan(&server)
	return server, err
}

// tryIndex evaluates the predicate and the expressions as the job's CREATE INDEX will, each on up to 100 rows (those of
// a partial index from the first 1000 blocks). The planner resolves the body of an SQL function also without a row. Only on rows
// that are there: a made-up row of nulls can take the server down, in a function that does not expect them.
func tryIndex(ctx context.Context, conn *pgx.Conn, ix imageIndex) error {
	var tries [2]string
	if err := conn.QueryRow(ctx, `SELECT format('SELECT pg_column_size(ROW(%1$s)) FROM ONLY %3$s LIMIT 100', pred, exprs, $2::text),
			format('SELECT pg_column_size(ROW(%2$s)) FROM ONLY %3$s WHERE %1$s AND ctid < ''(1000,0)'' LIMIT 100', pred, exprs, $2::text)
		FROM (SELECT coalesce('('||pg_get_expr(indpred, indrelid)||')', 'true') AS pred, coalesce(pg_get_expr(indexprs, indrelid), 'NULL') AS exprs
			FROM pg_index WHERE indexrelid = $1) i`, ix.OID, ix.Table).Scan(&tries[0], &tries[1]); err != nil {
		return err
	}
	for _, sql := range tries {
		if err := conn.PgConn().ExecParams(ctx, sql, nil, nil, nil, nil).Read().Err; err != nil {
			return err
		}
	}
	return nil
}

// The steps of changeIndex. Each can run twice.
const (
	dropOriginal = iota // the index the customer agreed to
	clearIndex          // what is there from another image, or half built
	buildIndex          // clearIndex, then the index anew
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
	if server, err := serverImage(ctx, conn); err != nil {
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
	// Only an index that the job built on this image is proven to be in its order. Never remove one with a different
	// definition, owner or dependency.
	if live != nil && (!live.Valid || ix.Image != image || step == buildIndex && live.OID != ix.OID) {
		if err := exec("DROP INDEX CONCURRENTLY " + name); err != nil {
			return err
		}
		live = nil
	}
	if ix.Image != image {
		ix.Image, ix.OID, ix.Done = image, 0, false
	}
	if step == clearIndex {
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
		ix.OID = live.OID
	}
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
