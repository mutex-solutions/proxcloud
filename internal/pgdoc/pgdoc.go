// Package pgdoc is a thin document store over PostgreSQL JSONB — the ProxCloud
// primary datastore. One table per document kind: (id text primary key,
// doc jsonb not null). It exposes only the primitives the app uses (get,
// find with a small filter-operator subset, insert, replace, set/unset,
// delete, count) — deliberately not a general query translator.
package pgdoc

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DB wraps the PostgreSQL connection pool.
type DB struct {
	Pool        *pgxpool.Pool
	lockMu      sync.Mutex
	lockPool    *pgxpool.Pool
	waitPool    *pgxpool.Pool
	sectionPool *pgxpool.Pool
}

// PoolOptions bounds the primary pool. A zero field keeps the default below.
type PoolOptions struct {
	// MaxConns is the most connections the pool opens. 0 = what the DSN says (pool_max_conns), else DefaultMaxConns.
	MaxConns int
	// MaxConnIdleTime closes a connection nobody used for this long; MaxConnLifetime closes one this old, so the
	// pool follows a failover or a changed address instead of holding connections for the life of the process.
	MaxConnIdleTime time.Duration
	MaxConnLifetime time.Duration
	// PeerTimeout is how long a server that stopped answering on the wire keeps a connection. 0 = the kernel's timers.
	PeerTimeout time.Duration
}

// DefaultMaxConns is the primary pool's size when neither the options nor the DSN say one. pgx's own default is the
// larger of 4 and the CPU count: on a pod limited to two CPUs that is 4 connections for every request, every job and
// every transaction that waits on a lock.
const DefaultMaxConns = 20

// Connect dials PostgreSQL using the configured DSN, with the default pool bounds.
func Connect(ctx context.Context, dsn string) (*DB, error) {
	return ConnectWith(ctx, dsn, PoolOptions{})
}

// ConnectWith is Connect with the pool's bounds set.
func ConnectWith(ctx context.Context, dsn string, opts PoolOptions) (*DB, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("pgdoc: primary database configuration invalid")
	}
	applyPoolOptions(cfg, dsn, opts)
	// Validate EVERY newly opened connection: a multihost DSN or failover must
	// not route later repo/auth/worker reads through a physical/read-only replica.
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error { return RequirePrimary(ctx, conn) }
	pool, err := pgxpool.NewWithConfig(cctx, cfg)
	if err != nil {
		return nil, errors.New("pgdoc: primary database connection unavailable")
	}
	if err := pool.Ping(cctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("pgdoc ping: %w", err)
	}
	if err := RequirePrimary(cctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	if err := ensureTimeFn(cctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &DB{Pool: pool}, nil
}

// applyPoolOptions sets the pool's bounds on a parsed config. A pool_max_conns in the DSN wins over the default,
// and an explicit option wins over both.
func applyPoolOptions(cfg *pgxpool.Config, dsn string, opts PoolOptions) {
	switch {
	case opts.MaxConns > 0:
		cfg.MaxConns = int32(min(opts.MaxConns, 10000))
	case !strings.Contains(dsn, "pool_max_conns"):
		cfg.MaxConns = DefaultMaxConns
	}
	if opts.MaxConnIdleTime > 0 {
		cfg.MaxConnIdleTime = opts.MaxConnIdleTime
	}
	if opts.MaxConnLifetime > 0 {
		cfg.MaxConnLifetime = opts.MaxConnLifetime
	}
	if opts.PeerTimeout > 0 {
		applyPeerTimeout(cfg, opts.PeerTimeout)
	}
}

// applyPeerTimeout ends connections to a server that went away without closing them: a machine that lost power, a cut
// network. The kernel's own timers take 150 s for a connection that waits and about 15 minutes for one that sent.
// It measures silence on the wire, not a statement: one that runs for an hour on a server that answers keeps its
// connection. A connect_timeout or a pool_ping_timeout above 0 in the DSN wins. The lock pools copy the config, so they have it too.
func applyPeerTimeout(cfg *pgxpool.Config, d time.Duration) {
	if cfg.ConnConfig.ConnectTimeout <= 0 {
		cfg.ConnConfig.ConnectTimeout = d / 2
	}
	if cfg.PingTimeout <= 0 { // the pool's check of a connection that was idle for over a second
		cfg.PingTimeout = d / 5
	}
	dialer := &net.Dialer{
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: d / 2, Interval: d / 5, Count: 3},
		Control:         userTimeout(d),
	}
	cfg.ConnConfig.DialFunc = dialer.DialContext
}

// ensureTimeFn installs pgdoc_ts(text) → timestamptz, an IMMUTABLE cast used by
// time-field expression indexes and sorts. Marking it immutable is safe because
// stored times are RFC3339 strings carrying their own offset, so the result is
// independent of the TimeZone GUC (unlike a bare ::timestamptz cast, which
// Postgres refuses to index).
func ensureTimeFn(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}) error {
	const ddl = `CREATE OR REPLACE FUNCTION pgdoc_ts(text) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS 'SELECT $1::timestamptz'`
	if _, err := q.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("pgdoc pgdoc_ts: %w", err)
	}
	return nil
}

// Ping verifies the server is reachable (used by the readiness probe).
func (d *DB) Ping(ctx context.Context) error {
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return d.Pool.Ping(pctx)
}

func (d *DB) Close(ctx context.Context) error {
	d.lockMu.Lock()
	lp, wp, sp := d.lockPool, d.waitPool, d.sectionPool
	d.lockMu.Unlock()
	if lp != nil {
		lp.Close()
	}
	if wp != nil {
		wp.Close()
	}
	if sp != nil {
		go sp.Close() // waits for sections that outlive their request; they do not hold up the end of the process
	}
	d.Pool.Close()
	return nil
}

// C returns the Store for a document table (mirrors db.Collection ergonomics).
func (d *DB) C(table string) *Store {
	return &Store{db: d, table: table}
}

// querier is satisfied by both the pool and a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type txKey struct{}
type txOwnerKey struct{}

// ErrInheritedTransaction identifies operations that must commit their durable
// fence before a caller starts its business transaction or external effects.
var ErrInheritedTransaction = errors.New("pgdoc: inherited transaction is not allowed")

// RejectInheritedTransaction rejects BOTH this DB's and another DB's transaction.
// It never strips context values or silently opens an independent nested commit.
func RejectInheritedTransaction(ctx context.Context) error {
	if ctx.Value(txKey{}) != nil || ctx.Value(txOwnerKey{}) != nil {
		return ErrInheritedTransaction
	}
	return nil
}

// Tx exposes only this DB's current WithTx transaction. It never starts an
// independent transaction: transactional outbox writes must join the business
// commit. Callers must not commit or roll back the returned handle themselves.
func (d *DB) Tx(ctx context.Context) (pgx.Tx, error) {
	tx, ok := ctx.Value(txKey{}).(pgx.Tx)
	if !ok || ctx.Value(txOwnerKey{}) != d {
		return nil, errors.New("pgdoc: transaction required on this database")
	}
	return tx, nil
}

// WithTx runs fn inside a transaction; every Store call made with the ctx fn
// receives executes on that transaction (commit on nil, rollback on error).
// This is the replacement for the old single-document atomic
// read-modify-write patterns (get-and-lock, upsert-if, OCC).
//
// Called inside another WithTx, fn joins that transaction (a nested BeginFunc on the pool would
// be a second transaction, deadlocking on rows the outer one locked).
func (d *DB) WithTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if _, ok := ctx.Value(txKey{}).(pgx.Tx); ok {
		if _, err := d.Tx(ctx); err != nil {
			return err
		}
		return fn(ctx)
	}
	var conn interface {
		Begin(context.Context) (pgx.Tx, error)
	} = d.Pool
	if lock, ok := ctx.Value(lockSessionKey{}).(lockedSession); ok {
		if lock.db != d {
			return errLockSessionOwner
		}
		conn = lock.session
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		tctx := context.WithValue(ctx, txKey{}, tx)
		return fn(context.WithValue(tctx, txOwnerKey{}, d))
	})
}

// LockXact takes an advisory lock on key until the surrounding WithTx ends. Unlike a row lock it
// also works for a key with no row behind it.
func (d *DB) LockXact(ctx context.Context, key string) error {
	_, err := d.q(ctx).Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key)
	return err
}

// LockXactShared is LockXact for holders that may run side by side: they wait only for a LockXact on the key, and it for them.
func (d *DB) LockXactShared(ctx context.Context, key string) error {
	_, err := d.q(ctx).Exec(ctx, "SELECT pg_advisory_xact_lock_shared(hashtext($1))", key)
	return err
}

// TryLockXact is LockXact without the wait: false when another session holds the lock.
func (d *DB) TryLockXact(ctx context.Context, key string) (ok bool, err error) {
	tx, err := d.Tx(ctx)
	if err != nil {
		return false, err
	}
	err = tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtext($1))", key).Scan(&ok)
	return ok, err
}

// WithAdvisoryLock holds a connection-level lock without wrapping fn in a SQL
// transaction. Long capture operations must commit their progress independently.
// A nonblocking loser returns acquired=false and never calls fn.
func (d *DB) WithAdvisoryLock(ctx context.Context, key string, try bool, fn func() error) (acquired bool, err error) {
	return d.WithAdvisoryLockSession(ctx, key, try, func(LockSession) error { return fn() })
}

// LockSession is the database session that holds an advisory lock. A statement run through it runs on that session, so
// it fails once the session, and with it the lock, is gone: a write made through it is made only while the lock is held.
// It is the caller's alone until fn returns (not safe for concurrent use).
type LockSession interface {
	querier
	Begin(context.Context) (pgx.Tx, error)
}

var errLockSessionOwner = errors.New("pgdoc: advisory lock belongs to another database")

type lockSessionKey struct{}
type lockedSession struct {
	db      *DB
	session LockSession
}

// WithoutAdvisoryLockSession stops routing queries to the lock session without releasing the lock.
func WithoutAdvisoryLockSession(ctx context.Context) context.Context {
	return context.WithValue(ctx, lockSessionKey{}, nil)
}

// WithTryAdvisoryLock runs fn only if the lock is free. Store calls and WithTx
// on the callback context use its lock session, so they fail if the lock
// connection is lost. Only acquisition is bounded, not the callback.
func (d *DB) WithTryAdvisoryLock(ctx context.Context, key string, fn func(context.Context) error) error {
	if err := RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err := d.WithAdvisoryLockSession(wait, key, true, func(s LockSession) error {
		return fn(context.WithValue(ctx, lockSessionKey{}, lockedSession{d, s}))
	})
	return err
}

// WithAdvisoryLockWait queues requests separately so waiters on a hot key
// cannot occupy every ordinary lock session. Only acquisition is bounded.
func (d *DB) WithAdvisoryLockWait(ctx context.Context, key string, shared bool, timeout time.Duration, fn func(context.Context) error) error {
	return d.withAdvisoryLockWait(ctx, key, shared, timeout, &d.waitPool, fn)
}

// WithJobAdvisoryLock waits up to one second for an exclusive lock on the
// ordinary pool, independent of queued requests.
func (d *DB) WithJobAdvisoryLock(ctx context.Context, key string, fn func(context.Context) error) error {
	return d.withAdvisoryLockWait(ctx, key, false, time.Second, &d.lockPool, fn)
}

// Nested locks reuse the caller's pinned session so concurrent holders cannot
// exhaust a pool waiting for a second connection.
func (d *DB) withAdvisoryLockWait(ctx context.Context, key string, shared bool, timeout time.Duration, pool **pgxpool.Pool, fn func(context.Context) error) (err error) {
	if err := RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var c *pgxpool.Conn
	if lock, ok := ctx.Value(lockSessionKey{}).(lockedSession); ok {
		c, ok = lock.session.(*pgxpool.Conn)
		if lock.db != d || !ok {
			return errLockSessionOwner
		}
	} else {
		c, err = d.advisoryConn(wait, pool, 8)
		if err != nil {
			return err
		}
		defer c.Release()
		ctx = context.WithValue(ctx, lockSessionKey{}, lockedSession{d, c})
	}
	query := "SELECT pg_advisory_lock(hashtext($1))"
	if shared {
		query = "SELECT pg_advisory_lock_shared(hashtext($1))"
	}
	if _, err = c.Exec(wait, query, key); err != nil {
		// Cancellation may race a grant; never pool an uncertain session.
		_ = c.Conn().Close(wait)
		return err
	}
	defer func() {
		if unlockErr := unlockAdvisory(c, key, shared); err == nil {
			err = unlockErr
		}
	}()
	return fn(ctx)
}

// WithAdvisoryLockSession is WithAdvisoryLock handing fn the lock's session (LockSession).
func (d *DB) WithAdvisoryLockSession(ctx context.Context, key string, try bool, fn func(LockSession) error) (acquired bool, err error) {
	c, err := d.advisoryLock(ctx, key, try, &d.lockPool, 8)
	if c == nil {
		return false, err
	}
	defer releaseAdvisoryLock(c, key)
	return true, fn(c)
}

// TryAdvisoryLock takes a session-level advisory lock on key on a dedicated connection of the lock
// pool and returns its release (idempotent). acquired=false (no error) when another session holds
// it. The lock also ends if the process dies (its connection closes). For holders that span long
// external work, where WithAdvisoryLock's callback shape does not fit.
func (d *DB) TryAdvisoryLock(ctx context.Context, key string) (release func(), acquired bool, err error) {
	c, err := d.advisoryLock(ctx, key, true, &d.lockPool, 8)
	if c == nil {
		return nil, false, err
	}
	return sync.OnceFunc(func() { releaseAdvisoryLock(c, key) }), true, nil
}

// LockSection adds cross-replica exclusion inside a local critical section. A project attach
// may already hold one of the eight ordinary advisory sessions when it needs the store lock.
// Keep these waits off that pool and off the primary pool used by the work itself.
func (d *DB) LockSection(ctx context.Context, key string) func() {
	if d == nil { // standalone clients
		return func() {}
	}
	return d.bestEffortLock(ctx, key, &d.sectionPool)
}

// A lost session ends exclusion, not the request. Check at release, without routing any
// work through the lock connection or changing its context. Never log the endpoint.
func (d *DB) bestEffortLock(ctx context.Context, key string, pool **pgxpool.Pool) func() {
	section, _, _ := strings.Cut(key, ":")
	c, err := d.advisoryLock(ctx, key, false, pool, 4)
	if err != nil {
		slog.Warn("shared lock unavailable; continuing without it", "section", section, "err", err)
		return func() {}
	}
	return func() {
		if err := releaseAdvisoryLock(c, key); err != nil {
			slog.Warn("shared lock lost during work", "section", section, "err", err)
		}
	}
}

// A nil connection without an error means a nonblocking try lost. Never wait for a
// connection with lockMu held: the pools must progress independently.
func (d *DB) advisoryLock(ctx context.Context, key string, try bool, pool **pgxpool.Pool, limit int32) (*pgxpool.Conn, error) {
	c, err := d.advisoryConn(ctx, pool, limit)
	if err != nil {
		return nil, err
	}
	if try {
		var acquired bool
		err = c.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtext($1))", key).Scan(&acquired)
		if err == nil && !acquired {
			c.Release()
			return nil, nil
		}
	} else {
		_, err = c.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", key)
	}
	if err != nil {
		// Cancellation can race the grant. Never pool a session of uncertain ownership.
		_ = c.Conn().Close(ctx)
		c.Release()
		return nil, err
	}
	return c, nil
}

func (d *DB) advisoryConn(ctx context.Context, pool **pgxpool.Pool, limit int32) (*pgxpool.Conn, error) {
	d.lockMu.Lock()
	if *pool == nil {
		cfg := d.Pool.Config()
		cfg.MinConns, cfg.MinIdleConns, cfg.MaxConns = 0, 0, limit
		if pool == &d.sectionPool { // a site's limits are for statements: waiting for another replica is no failure
			cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
				if err := RequirePrimary(ctx, c); err != nil {
					return err
				}
				// By name from pg_settings: an older server does not have them all.
				_, err := c.Exec(ctx, `SELECT set_config(name, '0', false) FROM pg_settings
					WHERE name IN ('lock_timeout', 'statement_timeout', 'transaction_timeout', 'idle_session_timeout')`)
				return err
			}
		}
		lp, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			d.lockMu.Unlock()
			return nil, err
		}
		*pool = lp
	}
	lp := *pool
	d.lockMu.Unlock()
	return lp.Acquire(ctx)
}

func releaseAdvisoryLock(c *pgxpool.Conn, key string) error {
	defer c.Release()
	return unlockAdvisory(c, key, false)
}

func unlockAdvisory(c *pgxpool.Conn, key string, shared bool) error {
	cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var held bool
	query := "SELECT pg_advisory_unlock(hashtext($1))"
	if shared {
		query = "SELECT pg_advisory_unlock_shared(hashtext($1))"
	}
	err := c.QueryRow(cleanup, query, key).Scan(&held)
	if err != nil {
		_ = c.Conn().Close(cleanup)
		return err
	}
	if !held {
		return errors.New("advisory lock no longer held")
	}
	return nil
}

func (d *DB) q(ctx context.Context) querier {
	if _, ok := ctx.Value(txKey{}).(pgx.Tx); ok {
		tx, err := d.Tx(ctx)
		if err != nil {
			return rejectedQuerier{err: err}
		}
		return tx
	}
	if lock, ok := ctx.Value(lockSessionKey{}).(lockedSession); ok {
		if lock.db != d {
			return rejectedQuerier{err: errLockSessionOwner}
		}
		return lock.session
	}
	return d.Pool
}

// Reject a wrong-DB context at EVERY Store SQL boundary, including reads and
// LockXact. Falling back to this pool would also break atomic business/outbox.
type rejectedQuerier struct{ err error }

func (q rejectedQuerier) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, q.err
}
func (q rejectedQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, q.err }
func (q rejectedQuerier) QueryRow(context.Context, string, ...any) pgx.Row {
	return rejectedRow{err: q.err}
}

type rejectedRow struct{ err error }

func (r rejectedRow) Scan(...any) error { return r.err }

// Per-process id state: a fixed random middle + a monotonic counter tail, so
// ids minted by one process sort in insertion order even within one second.
var (
	idProcRand = func() [5]byte {
		var r [5]byte
		if _, err := rand.Read(r[:]); err != nil {
			panic(fmt.Sprintf("pgdoc: rand: %v", err)) // crypto/rand never fails on supported platforms
		}
		return r
	}()
	idCounter = func() *atomic.Uint64 {
		var c atomic.Uint64
		var seed [8]byte
		if _, err := rand.Read(seed[:]); err != nil {
			panic(fmt.Sprintf("pgdoc: rand: %v", err))
		}
		c.Store(binary.BigEndian.Uint64(seed[:]) & 0xFFFF) // small start, room before wrap
		return &c
	}()
)

// NewID returns a 24-char hex id: 4 time bytes (unix seconds, big-endian) +
// 5 per-process random bytes + 3 counter bytes. Time-prefixed and
// counter-tailed so lexicographic order ≈ insertion order, which keyset
// (marker) paging and recency sorts rely on.
func NewID() string {
	var b [12]byte
	binary.BigEndian.PutUint32(b[:4], uint32(time.Now().Unix()))
	copy(b[4:9], idProcRand[:])
	n := idCounter.Add(1)
	b[9], b[10], b[11] = byte(n>>16), byte(n>>8), byte(n)
	return hex.EncodeToString(b[:])
}

// IsDup reports whether err is a unique-constraint violation (the duplicate-key
// signal repos branch on, e.g. get-or-create races).
func IsDup(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
