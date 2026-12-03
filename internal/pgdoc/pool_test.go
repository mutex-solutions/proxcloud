package pgdoc

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The pool's size: an explicit option, else what the DSN says, else DefaultMaxConns; never pgx's CPU-count default.
func TestApplyPoolOptions(t *testing.T) {
	const plain = "postgres://u:p@localhost:5432/db?sslmode=disable"
	const sized = plain + "&pool_max_conns=7"
	for _, c := range []struct {
		name string
		dsn  string
		opts PoolOptions
		max  int32
	}{
		{"default", plain, PoolOptions{}, DefaultMaxConns},
		{"the DSN's own size", sized, PoolOptions{}, 7},
		{"an option over the default", plain, PoolOptions{MaxConns: 50}, 50},
		{"an option over the DSN", sized, PoolOptions{MaxConns: 50}, 50},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := pgxpool.ParseConfig(c.dsn)
			if err != nil {
				t.Fatal(err)
			}
			applyPoolOptions(cfg, c.dsn, c.opts)
			if cfg.MaxConns != c.max {
				t.Fatalf("MaxConns = %d, want %d", cfg.MaxConns, c.max)
			}
		})
	}
	cfg, _ := pgxpool.ParseConfig(plain)
	idle, life := cfg.MaxConnIdleTime, cfg.MaxConnLifetime
	applyPoolOptions(cfg, plain, PoolOptions{})
	if cfg.MaxConnIdleTime != idle || cfg.MaxConnLifetime != life {
		t.Fatal("zero options changed the pool's lifetimes")
	}
	applyPoolOptions(cfg, plain, PoolOptions{MaxConnIdleTime: 5 * time.Minute, MaxConnLifetime: time.Hour})
	if cfg.MaxConnIdleTime != 5*time.Minute || cfg.MaxConnLifetime != time.Hour {
		t.Fatalf("idle %s, lifetime %s", cfg.MaxConnIdleTime, cfg.MaxConnLifetime)
	}
}
