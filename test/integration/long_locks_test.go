//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

// longCommands is a cluster whose commands run until end is closed.
type longCommands struct {
	*sbxCluster
	end          chan struct{}
	running, ran atomic.Int32
	together     atomic.Bool
}

func (c *longCommands) Exec(ctx context.Context, ns, pod, container string, argv []string, stdin []byte, limit int) (*kamajik8s.ExecResult, error) {
	if argv[0] != "sh" { // the question whether the runtime can end a command
		return c.sbxCluster.Exec(ctx, ns, pod, container, argv, stdin, limit)
	}
	if c.running.Add(1) > 1 {
		c.together.Store(true)
	}
	defer c.running.Add(-1)
	c.ran.Add(1)
	select {
	case <-c.end:
		return &kamajik8s.ExecResult{Stdout: "ok"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// seedStep is what a server create does under the provider's seed lock, on one of the eight sessions for advisory locks.
func seedStep(t *testing.T, db *pgdoc.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := pve.NewSeedArtifactRepo(db).Locked(ctx, "pve", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("the seed step of a server create: %v", err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never: ", what)
		}
	}
}

// Commands in a sandbox run one after the other, on all replicas, and leave the lock sessions to other customers' work.
func TestSandboxCommandsLeaveLockSessions(t *testing.T) {
	f := newSbxFixture(t, gatesHold)
	row := f.create()
	f.h.SetSandboxSafety(f.db.C("sandbox_safety"), nil)
	c := &longCommands{sbxCluster: f.cluster, end: make(chan struct{})}
	f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(c, es.SandboxConfig(), es.ID), nil
	})
	key := "sandbox-capture:sbx:pa:" + row.ExternalID
	_, release, held, err := lock.New(f.db).HoldWork(t.Context(), key, time.Minute, 0) // another replica's
	if err != nil || !held {
		t.Fatal(held, err)
	}
	const commands = 10
	codes := make(chan string, commands)
	var calls sync.WaitGroup
	end := sync.OnceFunc(func() { close(c.end) })
	defer calls.Wait()
	defer end()
	for range commands {
		calls.Go(func() {
			code, body := f.do(sbxA, http.MethodPost, "/project/pa/cloud/"+row.ID+"/action", `{"action":"EXEC","data":{"cmd":"sleep 600","timeoutSeconds":600}}`)
			codes <- fmt.Sprint(code, " ", body)
		})
	}
	time.Sleep(500 * time.Millisecond)
	if n := c.ran.Load(); n != 0 {
		t.Errorf("%d commands ran while another replica had the sandbox", n)
	}
	release()
	eventually(t, "a command runs", func() bool { return c.running.Load() == 1 })
	seedStep(t, f.db)
	end()
	calls.Wait()
	close(codes)
	for got := range codes {
		if !strings.HasPrefix(got, "200 ") {
			t.Errorf("a command: %s", got)
		}
	}
	if c.together.Load() || c.ran.Load() != commands {
		t.Errorf("%d commands ran, two at once: %v", c.ran.Load(), c.together.Load())
	}
	if n, err := f.db.C("shedLock").Count(t.Context(), pgdoc.M{"_id": key}); err != nil || n != 0 {
		t.Errorf("%d lock rows left of the sandbox: %v", n, err)
	}
}

// The long polls of runner pools leave the lock sessions too, and one pool still has one listener.
func TestRunnerListenersLeaveLockSessions(t *testing.T) {
	db := freshPG(t)
	s := runners.NewStore(db)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	end := make(chan struct{})
	var polls sync.WaitGroup
	var polling atomic.Int32
	for i := range 8 {
		id := fmt.Sprint("pool-", i)
		mustInsert(t, db, "runner_pool", pgdoc.M{"_id": id, "projectId": "pa"})
		polls.Go(func() {
			if err := s.WithListener(t.Context(), "pa", id, func(ctx context.Context, _ runners.Pool) error {
				polling.Add(1)
				<-end
				return ctx.Err()
			}); err != nil {
				t.Errorf("%s: %v", id, err)
			}
		})
	}
	defer polls.Wait()
	defer close(end)
	eventually(t, "eight pools poll", func() bool { return polling.Load() == 8 })
	seedStep(t, db)
	none := func(context.Context, runners.Pool) error { t.Error("a second listener of one pool"); return nil }
	if err := runners.NewStore(db).WithListener(t.Context(), "pa", "pool-0", none); !errors.Is(err, runners.ErrLeaseBusy) {
		t.Errorf("a second listener: %v", err)
	}
}

// PostgreSQL's jsonb refuses U+0000, so a create that carries it is refused before anything is on the cluster.
func TestSandboxCreateRefusesNUL(t *testing.T) {
	f := newSbxFixture(t, gatesHold)
	for _, field := range []string{`"name":"a\u0000b"`, `"metadata":{"a\u0000":"b"}`, `"metadata":{"a":"b\u0000"}`} {
		code, body := f.do(sbxA, http.MethodPost, "/project/pa/cloud", `{"type":"SANDBOX","data":{"template":"python",`+field+`}}`)
		if code != http.StatusBadRequest || f.cluster.count() != 0 {
			t.Errorf("%s: %d %s, %d on the cluster", field, code, body, f.cluster.count())
		}
	}
}

// Processes that connect in the same moment all start.
func TestProcessesConnectTogether(t *testing.T) {
	dsn := freshPG(t).Pool.Config().ConnString()
	for range 5 {
		var starts sync.WaitGroup
		for range 12 {
			starts.Go(func() {
				db, err := pgdoc.ConnectWith(t.Context(), dsn, pgdoc.PoolOptions{MaxConns: 1})
				if err != nil {
					t.Error(err)
					return
				}
				_ = db.Close(context.Background())
			})
		}
		starts.Wait()
	}
}
