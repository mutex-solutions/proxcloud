package config

import (
	"os"
	"testing"
	"time"
)

func TestProjectMetricsSwitch(t *testing.T) {
	path := t.TempDir() + "/config.yaml"
	t.Setenv("PROXCLOUD_CONFIG_FILE", path)
	for _, tc := range []struct {
		env, yaml string
		want      bool
	}{
		{"", "", false}, {"true", "", true}, {"", "proxcloud:\n  metrics:\n    project-enabled: true\n", true},
	} {
		t.Setenv("PROXCLOUD_PROJECT_METRICS_ENABLED", tc.env)
		if tc.yaml != "" {
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
		}
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.Server.ProjectMetricsEnabled != tc.want {
			t.Errorf("switch: want %t for %+v", tc.want, tc)
		}
	}
}

// The limits and the shutdown budget have defaults that are on, and every one of them can be set or switched off.
func TestServerLimitsAndPoolSettings(t *testing.T) {
	base := func(t *testing.T) {
		t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
		t.Setenv("PROXCLOUD_DB_URL", "postgres://primary/db")
		t.Setenv("PROXCLOUD_JOBS_RABBIT_FANOUT", "")
	}
	t.Run("defaults", func(t *testing.T) {
		base(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.Server.ProjectTokenMaxDays != 365 || c.Server.MaxBodyBytes != 1<<20 || c.Server.WriteRatePerMinute != 600 || c.Server.WriteBurst != 300 {
			t.Fatalf("limits = %+v", c.Server)
		}
		// A server create builds in a durable job, but a rebuild, an image made from a server and a load balancer
		// create still run inside their request: a rollout cut between a rebuild's detach and its disk move leaves a
		// server with no boot disk. The grace still covers them (15 minutes) with room to answer.
		if c.Server.ShutdownDelay != 5*time.Second || c.Server.ShutdownGrace != 16*time.Minute {
			t.Fatalf("shutdown = %s, %s", c.Server.ShutdownDelay, c.Server.ShutdownGrace)
		}
		if c.DB.MaxConns != 0 || c.DB.MaxConnIdleTime != 5*time.Minute || c.DB.MaxConnLifetime != time.Hour || c.DB.PeerTimeout != 0 || c.Jobs.SyncProjectTimeout != 5*time.Minute {
			t.Fatalf("pool = %+v, sync project timeout = %s", c.DB, c.Jobs.SyncProjectTimeout)
		}
	})
	t.Run("set", func(t *testing.T) {
		base(t)
		for k, v := range map[string]string{
			"PROXCLOUD_PROJECT_TOKEN_MAX_DAYS": "0", "PROXCLOUD_SERVER_MAX_BODY_BYTES": "0", "PROXCLOUD_SERVER_WRITE_RATE_PER_MINUTE": "0", "PROXCLOUD_SERVER_WRITE_BURST": "7",
			"PROXCLOUD_SERVER_SHUTDOWN_DELAY": "0s", "PROXCLOUD_SERVER_SHUTDOWN_GRACE": "90s",
			"PROXCLOUD_DB_MAX_CONNS": "50", "PROXCLOUD_DB_MAX_CONN_IDLE_TIME": "1m", "PROXCLOUD_DB_MAX_CONN_LIFETIME": "30m", "PROXCLOUD_DB_PEER_TIMEOUT": "10s",
			"PROXCLOUD_JOBS_SYNC_PROJECT_TIMEOUT": "0",
		} {
			t.Setenv(k, v)
		}
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.Server.ProjectTokenMaxDays != 0 || c.Server.MaxBodyBytes != 0 || c.Server.WriteRatePerMinute != 0 || c.Server.WriteBurst != 7 || c.Server.ShutdownDelay != 0 || c.Server.ShutdownGrace != 90*time.Second {
			t.Fatalf("server = %+v", c.Server)
		}
		if c.DB.MaxConns != 50 || c.DB.MaxConnIdleTime != time.Minute || c.DB.MaxConnLifetime != 30*time.Minute || c.DB.PeerTimeout != 10*time.Second || c.Jobs.SyncProjectTimeout != 0 {
			t.Fatalf("pool = %+v, sync project timeout = %s", c.DB, c.Jobs.SyncProjectTimeout)
		}
	})
	t.Run("refused a peer timeout past the kernel's range", func(t *testing.T) {
		base(t)
		t.Setenv("PROXCLOUD_DB_PEER_TIMEOUT", "24h")
		if c, err := Load(); err == nil && c.Validate() == nil {
			t.Fatal("24h was accepted")
		}
	})
	for k, v := range map[string]string{
		"PROXCLOUD_PROJECT_TOKEN_MAX_DAYS": "366", "PROXCLOUD_SERVER_MAX_BODY_BYTES": "-1", "PROXCLOUD_SERVER_WRITE_RATE_PER_MINUTE": "many", "PROXCLOUD_DB_MAX_CONNS": "-5",
		"PROXCLOUD_SERVER_SHUTDOWN_GRACE": "3h", "PROXCLOUD_SERVER_SHUTDOWN_DELAY": "-1s", "PROXCLOUD_DB_MAX_CONN_LIFETIME": "soon", "PROXCLOUD_DB_PEER_TIMEOUT": "1s",
	} {
		t.Run("refused "+k+"="+v, func(t *testing.T) {
			base(t)
			t.Setenv(k, v)
			c, err := Load()
			if err == nil {
				err = c.Validate()
			}
			if err == nil {
				t.Fatal("a setting that cannot be meant was accepted")
			}
		})
	}
}
