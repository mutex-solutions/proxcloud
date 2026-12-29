//go:build integration

package integration

import (
	"bytes"
	"context"
	"io"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// TestPoolNoticesDeadPrimary: the primary stops answering and closes nothing, as a machine does that lost power, and
// later the same address leads to another server, as the database's Service does after a promotion.
//
// The address is a relay in a container (busybox nc, one process per connection). To go silent, the relay's network
// namespace gets a blackhole route to the test: the kernel there drops every packet towards the pool, acknowledgements
// and keepalive answers included, and sends no reset. A relay inside the test process could not show this: its kernel
// would go on acknowledging. The test therefore dials container addresses, which needs Docker on this Linux host.
//
// Before the cut a statement that runs longer than every timer of the pool must end well: the timers measure the
// server's silence on the wire, not a statement's length.
func TestPoolNoticesDeadPrimary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a route to container addresses: Docker on a Linux host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	bg := context.Background() // what a request has: no deadline

	dsn := func(ip string) string {
		return "postgres://proxcloud:proxcloud@" + ip + ":5432/proxcloud_test?sslmode=disable"
	}
	// A server with the table, and its address among the containers.
	server := func() (*tcpostgres.PostgresContainer, string, *pgdoc.DB) {
		t.Helper()
		c, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("proxcloud_test"),
			tcpostgres.WithUsername("proxcloud"), tcpostgres.WithPassword("proxcloud"), tcpostgres.BasicWaitStrategies())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
		ip, err := c.ContainerIP(ctx)
		if err != nil {
			t.Fatal(err)
		}
		direct, err := pgdoc.Connect(ctx, dsn(ip))
		if err != nil {
			t.Fatalf("no route to the container address %s: %v", ip, err)
		}
		t.Cleanup(func() { direct.Close(bg) })
		if err := direct.C("ha").Ensure(ctx); err != nil {
			t.Fatal(err)
		}
		return c, ip, direct
	}
	old, oldIP, _ := server()
	// It stands for the standby that is promoted. The pool cannot tell the two apart: it sees a server that is silent
	// and then, at the same address, a writable one.
	_, nextIP, next := server()

	relay, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:              "postgres:17-alpine",
			Entrypoint:         []string{"sh", "-c", "echo " + oldIP + ` > /to; exec nc -lk -p 5432 -e sh -c 'exec nc "$(cat /to)" 5432'`},
			HostConfigModifier: func(hc *container.HostConfig) { hc.CapAdd = []string{"NET_ADMIN"} },
		},
		Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = relay.Terminate(bg) })
	relayIP, err := relay.ContainerIP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sh := func(cmd string) {
		t.Helper()
		code, r, err := relay.Exec(ctx, []string{"sh", "-c", cmd}, tcexec.Multiplexed())
		var out bytes.Buffer
		if r != nil {
			_, _ = io.Copy(&out, r)
		}
		if err != nil || code != 0 {
			t.Fatalf("%s: exit %d %v\n%s", cmd, code, err, out.String())
		}
	}
	// The address the relay sees the test under, once the relay listens.
	var me string
	for start := time.Now(); me == ""; time.Sleep(200 * time.Millisecond) {
		if c, err := net.DialTimeout("tcp", relayIP+":5432", time.Second); err == nil {
			me = c.LocalAddr().(*net.TCPAddr).IP.String()
			c.Close()
		} else if time.Since(start) > 30*time.Second {
			t.Fatalf("the relay does not listen: %v", err)
		}
	}

	const conns = 8
	db, err := pgdoc.ConnectWith(ctx, dsn(relayIP), pgdoc.PoolOptions{MaxConns: conns, PeerTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !t.Failed() { // a pool whose users still wait would hold the close as long
			db.Close(bg)
		}
	})
	col := db.C("ha")
	serverOf := func() (ip string) {
		t.Helper()
		if err := db.Pool.QueryRow(ctx, `SELECT host(inet_server_addr())`).Scan(&ip); err != nil {
			t.Fatal(err)
		}
		return ip
	}
	if got := serverOf(); got != oldIP {
		t.Fatalf("the relay leads to %s, want the first server %s", got, oldIP)
	}

	// 1. A long statement on a server that answers: 15 s without a byte from the server, past the keepalive (11 s),
	// the unacknowledged-data bound (10 s), the connect bound (5 s) and the ping bound (2 s).
	if _, err := db.Pool.Exec(bg, `SELECT pg_sleep(15)`); err != nil {
		t.Fatalf("a long statement on a healthy server was cut: %v", err)
	}

	// 2. The pool is full of connections: one is held, one runs a statement, the others idle.
	held := make([]*pgxpool.Conn, conns)
	for i := range held {
		if held[i], err = db.Pool.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range held[1:] {
		c.Release()
	}
	inFlight := make(chan error, 1)
	go func() {
		_, err := db.Pool.Exec(bg, `SELECT pg_sleep(600)`)
		inFlight <- err
	}()
	time.Sleep(2 * time.Second) // the statement is with the server, and the idle connections are idle long enough for a ping

	// 3. The cut. The connection still held is a transaction between two statements: it sends its next one now.
	sh("ip route add blackhole " + me)
	cut := time.Now()
	nextStatement := make(chan error, 1)
	go func() {
		_, err := held[0].Exec(bg, `SELECT 1`)
		held[0].Release()
		nextStatement <- err
	}()
	// fails runs what must fail on a silent server, and fails the test if it is not back in time.
	fails := func(what string, limit time.Duration, fn func() error) {
		t.Helper()
		done := make(chan error, 1)
		start := time.Now()
		go func() { done <- fn() }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("%s: no error from a server that does not answer", what)
			}
			t.Logf("%s: failed after %s: %v", what, time.Since(start).Round(100*time.Millisecond), err)
		case <-time.After(limit):
			t.Fatalf("%s: still waits after %s", what, limit)
		}
	}
	fails("readiness", 3*time.Second, func() error {
		probe, cancelProbe := context.WithTimeout(bg, time.Second)
		defer cancelProbe()
		return db.Ping(probe)
	})
	// A request that comes now checks idle connections, 2 s each until the keepalive ends the rest, then dials for 5 s.
	fails("a request after the cut", 20*time.Second, func() error {
		_, err := col.InsertOne(bg, pgdoc.M{"n": "lost"})
		return err
	})
	// The two that were under way when the cut came. The running statement has nothing unacknowledged: only the
	// keepalive tells, about 11 s after the cut. The next statement of the transaction was sent and is never
	// acknowledged: keepalive is silent then, and the bound on unacknowledged data ends it after 10 s (the kernel
	// alone would go on for about 15 minutes).
	for what, ch := range map[string]chan error{"the running statement": inFlight, "the next statement of a transaction": nextStatement} {
		select {
		case err := <-ch:
			if err == nil {
				t.Fatalf("%s returned no error", what)
			}
			t.Logf("%s: failed %s after the cut: %v", what, time.Since(cut).Round(100*time.Millisecond), err)
		case <-time.After(time.Until(cut.Add(20 * time.Second))):
			t.Fatalf("%s still waits 20 s after the cut", what)
		}
	}

	// 4. The old server is gone for good, and the address leads to the new one.
	if err := testcontainers.TerminateContainer(old); err != nil {
		t.Fatal(err)
	}
	sh("echo " + nextIP + " > /to && ip route del blackhole " + me)
	start := time.Now()
	id, err := col.InsertOne(bg, pgdoc.M{"n": "after"})
	if err != nil {
		t.Fatalf("the first request after the promotion: %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the first request after the promotion took %s", took)
	}
	if err := db.Ping(bg); err != nil {
		t.Fatalf("readiness after the promotion: %v", err)
	}
	if got := serverOf(); got != nextIP {
		t.Fatalf("the pool talks to %s, want the new server %s", got, nextIP)
	}
	var doc pgdoc.M
	if found, err := next.C("ha").Get(ctx, id, &doc); err != nil || !found {
		t.Fatalf("the row is not on the new server: found=%v err=%v", found, err)
	}
}
