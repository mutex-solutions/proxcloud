package pve

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// lockID is the lock lockTimeout names; Proxmox's lock of cluster.fw is "firewall-cluster".
var lockID atomic.Value

func init() { lockID.Store("firewall-cluster") }

// lockTimeout answers as Proxmox does when a cfs lock could not be had: a 500 whose reason phrase says so.
func lockTimeout(w http.ResponseWriter) {
	conn, buf, _ := w.(http.Hijacker).Hijack()
	_, _ = buf.WriteString("HTTP/1.1 500 cfs-lock '" + lockID.Load().(string) + "' error: got lock request timeout\r\n" +
		"Content-Length: 13\r\nConnection: close\r\n\r\n{\"data\":null}")
	_ = buf.Flush()
	_ = conn.Close()
}

// Spike V8: four writers at once made Proxmox time out its own lock. Writes to the datacenter's firewall file go one at
// a time per provider, across Clients (each request builds its own), whoever writes. Reads and a VM's own firewall
// are not held: the control that shows the fake sees calls side by side.
func TestClusterFirewallWritesGoOneAtATime(t *testing.T) {
	var inFlight, most atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := inFlight.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		_, _ = w.Write([]byte(`{"data":null}`))
	}))
	defer srv.Close()
	cfg := Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}
	run := func(call func(c *Client) error) int32 {
		t.Helper()
		most.Store(0)
		var wg sync.WaitGroup
		for range 8 {
			c, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			wg.Go(func() {
				if err := call(c); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return most.Load()
	}
	ctx := context.Background()
	writers := []func(c *Client) error{
		func(c *Client) error { return c.AddFirewallRule(ctx, "g1", FirewallRule{Type: "in", Action: "ACCEPT"}) },
		func(c *Client) error { return c.CreateFirewallGroup(ctx, "g2", "st:p:x") },
		func(c *Client) error { return c.AddClusterIPSetEntry(ctx, "s1", "10.0.0.1/32", false) },
		func(c *Client) error { return c.AddClusterFirewallRule(ctx, FirewallRule{Type: "in", Action: "DROP"}) },
		func(c *Client) error { return c.DeleteFirewallRule(ctx, "g1", 0, "") },
	}
	for i, write := range writers {
		if n := run(write); n != 1 {
			t.Errorf("writer %d: %d writes reached Proxmox at once, want 1", i, n)
		}
	}
	if n := run(func(c *Client) error { _, err := c.ListFirewallGroups(ctx); return err }); n < 2 {
		t.Fatalf("control: reads were never side by side (%d at most): the fake cannot see parallel calls", n)
	}
	if n := run(func(c *Client) error { return c.AddVMGroupRule(ctx, "n1", 100, "g1") }); n < 2 {
		t.Fatalf("a VM's own firewall file was held to one writer (%d at most): only cluster.fw shares Proxmox's lock", n)
	}
}

// Spike V8: "cfs-lock 'firewall-cluster' error: got lock request timeout" means the write did not run. It is sent
// again, and after the last try the caller gets ErrFirewallBusy (409, "try again"), never the 500. Any other error is
// not sent again.
func TestClusterFirewallLockTimeoutIsTriedAgain(t *testing.T) {
	pause := clusterFirewallPause
	clusterFirewallPause = 0
	t.Cleanup(func() { clusterFirewallPause = pause })
	var calls, timeouts atomic.Int32
	var other atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		switch {
		case other.Load():
			http.Error(w, "boom", http.StatusInternalServerError)
		case timeouts.Add(-1) >= 0:
			lockTimeout(w)
		default:
			_, _ = w.Write([]byte(`{"data":null}`))
		}
	}))
	defer srv.Close()
	c, _ := New(Config{APIURL: srv.URL, TokenID: "t", Secret: "s"})
	ctx := context.Background()
	add := func() error { return c.AddFirewallRule(ctx, "g1", FirewallRule{Type: "in", Action: "ACCEPT"}) }

	calls.Store(0)
	timeouts.Store(2)
	if err := add(); err != nil || calls.Load() != 3 {
		t.Fatalf("two lock timeouts then a free lock: %v after %d calls, want success after 3", err, calls.Load())
	}
	calls.Store(0)
	timeouts.Store(100)
	err := add()
	if !errors.Is(err, ErrFirewallBusy) || calls.Load() != int32(clusterFirewallTries) {
		t.Fatalf("a lock that never frees: %v after %d calls, want ErrFirewallBusy after %d", err, calls.Load(), clusterFirewallTries)
	}
	var ce *ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("ErrFirewallBusy must be a ConflictError (the tenant's 409 with its sentence): %T", err)
	}
	calls.Store(0)
	other.Store(true)
	if err := add(); err == nil || errors.Is(err, ErrFirewallBusy) || calls.Load() != 1 {
		t.Fatalf("another 500: %v after %d calls, want it as it is after 1", err, calls.Load())
	}
	other.Store(false)
	// The same words under another lock id come from inside a write that may have run: not sent again.
	lockID.Store("file-user_cfg")
	calls.Store(0)
	timeouts.Store(100)
	if err := add(); err == nil || errors.Is(err, ErrFirewallBusy) || calls.Load() != 1 {
		t.Fatalf("another lock's timeout: %v after %d calls, want it as it is after 1", err, calls.Load())
	}
	lockID.Store("firewall-cluster")
	calls.Store(0)
	timeouts.Store(100)
	if _, err := c.ListFirewallGroups(ctx); err == nil || calls.Load() != 1 {
		t.Fatalf("a read: %v after %d calls; only writes wait on cluster.fw's lock", err, calls.Load())
	}
}

// The site total (spike V8): every rule of the cluster list, of every group and every entry of every IP set, whoever
// made them.
func TestFirewallFileLinesCountsTheWholeFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]string{
			"/api2/json/cluster/firewall/rules":     `[{"pos":0},{"pos":1}]`,
			"/api2/json/cluster/firewall/groups":    `[{"group":"g1","comment":"st:p1:web"},{"group":"g2","comment":"made by hand"}]`,
			"/api2/json/cluster/firewall/groups/g1": `[{"pos":0},{"pos":1},{"pos":2}]`,
			"/api2/json/cluster/firewall/groups/g2": `[{"pos":0}]`,
			"/api2/json/cluster/firewall/ipset":     `[{"name":"s1"},{"name":"s2"}]`,
			"/api2/json/cluster/firewall/ipset/s1":  `[{"cidr":"10.0.0.1"},{"cidr":"10.0.0.2"},{"cidr":"10.0.0.3"},{"cidr":"10.0.0.4"}]`,
			"/api2/json/cluster/firewall/ipset/s2":  `[]`,
		}[r.URL.Path]
		if body == "" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"data":` + body + `}`))
	}))
	defer srv.Close()
	s, err := NewService(Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "pve", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.FirewallFileLines(context.Background()); err != nil || n != 2+3+1+4 {
		t.Fatalf("%d lines, %v: want 10", n, err)
	}
}
