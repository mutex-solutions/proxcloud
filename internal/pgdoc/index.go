package pgdoc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Index is an expression index on a table that may hold millions of rows (BuildIndexes). Small tables use EnsureIndex.
type Index struct {
	Table  string
	Name   string
	Fields []IndexField
	// Columns is for a table with columns of its own instead of documents, as written in SQL. Its owner has created it before.
	Columns string
}

func (ix Index) exprs() string {
	if ix.Columns != "" {
		return " (" + ix.Columns + ")"
	}
	return indexExprs(ix.Fields)
}

// BuildIndexes builds the indexes that are missing while the table is read and written, also by an older version, and
// returns once they all stand or ctx ended. It runs beside the API: a build takes minutes on a large table and waits for
// every transaction that is older than itself, a backup for example. Several replicas may call it, one of them builds.
// What fails is logged and tried again, after a minute first and after an hour at most: each try reads the whole table.
func (d *DB) BuildIndexes(ctx context.Context, log *slog.Logger, indexes []Index) {
	for wait := time.Minute; ; wait = min(wait*2, time.Hour) {
		done, err := d.buildIndexes(ctx, log, indexes)
		if done || ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Error("database indexes not built: the portal works without them, its large lists are slow", "retryIn", wait.String(), "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// buildIndexes is one try. done is false without an error when another replica is at it. That lock is only tried for: a
// session that waits for it holds a snapshot, which the build of the other one would wait for.
func (d *DB) buildIndexes(ctx context.Context, log *slog.Logger, indexes []Index) (done bool, err error) {
	done, err = d.WithAdvisoryLockSession(ctx, "pgdoc-build-indexes", true, func(s LockSession) error {
		return d.buildIndexesOn(ctx, s, log, indexes)
	})
	return done && err == nil, err
}

// buildIndexesOn builds on the session that holds the lock, so a build never goes on without it.
func (d *DB) buildIndexesOn(ctx context.Context, s LockSession, log *slog.Logger, indexes []Index) error {
	// A limit that the operator set for the portal's statements is not meant for a build.
	if _, err := s.Exec(ctx, "SET statement_timeout = 0"); err != nil {
		return err
	}
	defer func() { _, _ = s.Exec(context.WithoutCancel(ctx), "RESET statement_timeout") }()
	var taken error
	for _, ix := range indexes {
		table := d.C(ix.Table)
		if ix.Columns == "" {
			if err := table.Ensure(ctx); err != nil {
				return err
			}
		}
		name := table.indexIdent(ix.Name)
		var valid, ours bool
		err := s.QueryRow(ctx, "SELECT indisvalid, indrelid = to_regclass($2) AND NOT indisunique FROM pg_index WHERE indexrelid = to_regclass($1)",
			name, table.ident()).Scan(&valid, &ours)
		exists := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if ours {
			if ours, err = sameIndex(ctx, s, table, name, ix.exprs()); err != nil {
				return fmt.Errorf("compare index %s: %w", name, err)
			}
		}
		if exists && !ours { // not built here: it stays, and the other indexes are still built
			// Its definition stays out of the log: a condition can hold any value.
			taken = errors.Join(taken, fmt.Errorf("the name of index %s is taken by another one, on another table or with another definition: rename or drop that", name))
			continue
		}
		if valid {
			continue
		}
		if exists { // a build that broke off leaves an index that is written and never read
			log.Warn("removing a database index whose build broke off", "index", ix.Table+"_"+ix.Name)
			if _, err := s.Exec(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+name); err != nil {
				return fmt.Errorf("index %s: %w", name, err)
			}
		}
		log.Info("building a database index, the portal stays in use", "index", ix.Table+"_"+ix.Name)
		start := time.Now()
		if _, err := s.Exec(ctx, "CREATE INDEX CONCURRENTLY "+name+" ON "+table.ident()+ix.exprs()); err != nil {
			return fmt.Errorf("index %s: %w", name, err)
		}
		// PostgreSQL has no statistics of an expression before the next ANALYZE, and takes every organization for a small one.
		if _, err := s.Exec(ctx, "ANALYZE "+table.ident()); err != nil {
			return fmt.Errorf("analyze %s: %w", table.ident(), err)
		}
		log.Info("database index built", "index", ix.Table+"_"+ix.Name, "took", time.Since(start).Round(time.Millisecond).String())
	}
	return taken
}

// sameIndex reports whether the index name on table is a plain index on exprs. PostgreSQL rewrites expressions, so it is
// asked how it writes this index on an empty copy of the table, which is rolled back (and not TEMP: that is a right which
// the portal needs nowhere else).
func sameIndex(ctx context.Context, s LockSession, table *Store, name, exprs string) (bool, error) {
	tx, err := s.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, ddl := range []string{
		"CREATE TABLE pgdoc_wanted (LIKE " + table.ident() + ")",
		"CREATE INDEX pgdoc_wanted_index ON pgdoc_wanted" + exprs,
	} {
		if _, err := tx.Exec(ctx, ddl); err != nil {
			return false, err
		}
	}
	var have, want string
	if err := tx.QueryRow(ctx, "SELECT pg_get_indexdef(to_regclass($1)), pg_get_indexdef('pgdoc_wanted_index'::regclass)", name).Scan(&have, &want); err != nil {
		return false, err
	}
	_, have, _ = strings.Cut(have, " USING ") // before it are the names of the index and the table
	_, want, _ = strings.Cut(want, " USING ")
	return have == want, nil
}
