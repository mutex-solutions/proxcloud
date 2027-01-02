//go:build integration

package project

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

const (
	turnGitToken = "fixture-installation-token"
	turnBaseSHA  = "0123456789abcdef0123456789abcdef01234567"
)

// turnCluster keeps the CR independently of the worker's context, like the cluster would after a worker dies.
type turnCluster struct {
	fitAPI
	site                *codingSite
	mu                  sync.Mutex
	crs                 map[string]map[string]any
	createBudget        time.Duration
	clones, starts      int
	appliesPatch, stops int
	exit                string
	diff                kamajik8s.ExecResult
	crashAt             string
	crash               func()
	failDelete          bool
	failApply           bool
	failInstall         bool
	notReady            bool
	maxTimeout          int
}

func (c *turnCluster) ApplyCR(ctx context.Context, _, _, kind string, obj map[string]any) error {
	if kind != sandbox.CRPlural {
		return nil
	}
	if pgdoc.RejectInheritedTransaction(ctx) != nil {
		c.site.Error("cluster create inherited a transaction")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if deadline, ok := ctx.Deadline(); ok {
		c.createBudget = time.Until(deadline)
	}
	cr := runtimeCopy(obj)
	data := cr["metadata"].(map[string]any)
	ann := data["annotations"].(map[string]any)
	ann[sandbox.AnnotationExecKill] = "false"
	ann[sandbox.AnnotationRunningSince] = time.Now().UTC().Format(time.RFC3339)
	delete(ann, sandbox.AnnotationStartupPending)
	data["uid"] = data["name"]
	if !c.notReady {
		cr["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	}
	c.crs[data["name"].(string)] = cr
	c.hit("create")
	return nil
}

// ready ends the wait for all sandboxes. The caller holds the lock.
func (c *turnCluster) ready() {
	c.notReady = false
	for _, cr := range c.crs {
		cr["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	}
}

func (c *turnCluster) hit(step string) {
	if c.crashAt == step {
		c.crashAt = ""
		c.crash()
	}
}

func (c *turnCluster) GetCR(_ context.Context, _, _, _, _, id string) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return runtimeCopy(c.crs[id]), nil
}

// GetCore is asked for the pod of a sandbox that is not ready: none yet.
func (c *turnCluster) GetCore(context.Context, string, string, string) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hit("wait")
	return nil, nil
}

func (c *turnCluster) ListCRs(context.Context, string, string, string, string, string) ([]map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var rows []map[string]any
	for _, cr := range c.crs {
		rows = append(rows, runtimeCopy(cr))
	}
	return rows, nil
}

func (c *turnCluster) MergePatchCR(ctx context.Context, _, _, _, _, id string, _ map[string]any) (map[string]any, error) {
	return c.GetCR(ctx, "", "", "", "", id)
}

func (c *turnCluster) DeleteCR(_ context.Context, _, _, _, _, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failDelete {
		return errors.New("temporary delete error")
	}
	delete(c.crs, id)
	c.hit("delete")
	return nil
}

func (c *turnCluster) Exec(ctx context.Context, _, _, _ string, argv []string, input []byte, _ int) (*kamajik8s.ExecResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pgdoc.RejectInheritedTransaction(ctx) != nil || coding.Contains([]byte(strings.Join(argv, " ")), codingKeyMark, turnGitToken, codingMark) {
		c.site.Error("exec inherited a transaction or put private input in argv")
	}
	verb := "install"
	if len(argv) > 4 && argv[3] == "run.sh" {
		verb = argv[4]
	}
	out := &kamajik8s.ExecResult{}
	switch verb {
	case "install":
		if c.failInstall {
			out.ExitCode = 1
		}
	case "clone":
		c.clones++
		if string(input) != turnGitToken || argv[6] != turnBaseSHA {
			c.site.Error("clone did not receive the scoped token and fixed base")
		}
	case "apply":
		c.appliesPatch++
		if c.failApply {
			out.ExitCode = 2
		}
	case "start":
		if !bytes.HasPrefix(input, []byte(codingKeyMark)) || !bytes.Contains(input, []byte(codingMark)) {
			c.site.Error("start did not receive key and text on stdin")
		}
		if n := c.site.count(`SELECT count(*) FROM coding_tasks WHERE doc->>'state'='working' AND doc->>'dispatched'='true'`); n != 1 {
			c.site.Error("start preceded the committed dispatch")
		}
		c.starts++
	case "poll":
		out.Stdout = c.exit
	case "stop":
		c.stops++
		c.exit = "exit 130\n"
	case "diff":
		*out = c.diff
	case "events":
		out.Stdout = strings.Repeat("\n", 1<<20-100) + fmt.Sprintf(`{"type":"result","subtype":"success","is_error":false,"result":%q}`, "Answer "+codingKeyMark)
	case "errors":
		out.Stdout = "Tail " + codingKeyMark
	default:
		c.site.Error("unexpected sandbox command")
	}
	c.hit(verb)
	return out, ctx.Err()
}

func turnPatch(t *testing.T, line string) kamajik8s.ExecResult {
	t.Helper()
	raw := fmt.Sprintf("diff --git a/note b/note\nnew file mode 100644\nindex %040d..%s\n--- /dev/null\n+++ b/note\n@@ -0,0 +1 @@\n+%s\n", 0, coding.BlobID([]byte(line+"\n")), line)
	packed, err := coding.Pack([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return kamajik8s.ExecResult{Stdout: base64.StdEncoding.EncodeToString(packed)}
}

func newTurnCluster(s *codingSite) *turnCluster {
	s.Helper()
	a := &turnCluster{site: s, crs: make(map[string]map[string]any), exit: "exit 0\n", diff: turnPatch(s.T, "saved"),
		maxTimeout: 960} // clamps the 30-minute request to 11 minutes plus cleanup
	a.nodes = []map[string]any{{"metadata": map[string]any{"name": "ready"}, "status": map[string]any{
		"allocatable": map[string]any{"cpu": "8", "memory": "32Gi"},
		"conditions":  []any{map[string]any{"type": "Ready", "status": "True"}},
	}}}
	s.h.sandboxFor = func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		cfg := es.SandboxConfig()
		cfg.Limits.MaxTimeoutSeconds = a.maxTimeout
		return sandbox.NewWithAPI(a, cfg, es.ID), nil
	}
	return a
}

func turnGitHub(t *testing.T) *int {
	t.Helper()
	var heads int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/12/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Repositories []int64 `json:"repository_ids"`
			Permissions  map[string]string
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || !slices.Equal(body.Repositories, []int64{35}) || len(body.Permissions) != 1 || body.Permissions["contents"] != "read" {
			t.Error("token is not read-only for one repository")
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"expires_at":%q,"token":%q,"permissions":{"metadata":"read","contents":"read"},"repositories":[{"id":35,"full_name":"org/p"}]}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), turnGitToken)
	})
	mux.HandleFunc("GET /repos/org/p/git/ref/heads/main", func(w http.ResponseWriter, r *http.Request) {
		heads++
		if r.Header.Get("Authorization") != "Bearer "+turnGitToken {
			t.Error("branch did not use scoped token")
		}
		fmt.Fprintf(w, `{"ref":"refs/heads/main","object":{"type":"commit","sha":%q}}`, turnBaseSHA)
	})
	transport := http.DefaultTransport
	http.DefaultTransport = fakeGitHubHost{mux, transport}
	t.Cleanup(func() { http.DefaultTransport = transport })
	return &heads
}

func newCodingRunSite(t *testing.T) (*codingSite, *CodingRunner, string) {
	t.Helper()
	s := newCodingSite(t)
	s.on()
	s.must(s.h.cloud.DB().C("users").Upsert(s.ctx, "owner-p", &user.User{ID: "owner-p", Sub: "owner-p"}))
	key, err := s.h.coding.store.AddKey(s.ctx, "p", "Fixture", "anthropic", codingKeyMark, "owner-p")
	s.must(err)
	return s, &CodingRunner{Handler: s.h, Jobs: s.h.coding.jobs}, key.ID
}

func enqueueTurn(s *codingSite, key, startKey string) *coding.Task {
	s.Helper()
	out := s.do(codingOwner, "POST", codingBase+"/tasks", codingStartBody(key, codingMark), 200, "Idempotency-Key", startKey)
	task, err := s.h.coding.store.Task(s.ctx, "p", out["id"].(string))
	s.must(err)
	return task
}

func runTurnStep(s *codingSite, r *CodingRunner) {
	s.Helper()
	_, err := s.h.cloud.DB().Pool.Exec(s.ctx, `UPDATE durable_job SET next_at=clock_timestamp() WHERE state='pending'`)
	s.must(err)
	did, err := r.RunOnce(s.ctx)
	s.must(err)
	if !did {
		s.Fatal("turn job not claimed")
	}
}

func TestCodingRunnerStartupBudget(t *testing.T) {
	s, r, key := newCodingRunSite(t)
	turnGitHub(t)
	a := newTurnCluster(s)
	startup := sandbox.StartupConfig{TotalSeconds: sandbox.MaxStartupSeconds}
	es, err := s.h.esSvc.Get(s.ctx, "svc")
	s.must(err)
	es.Config["sandbox"].(map[string]any)["startup"] = startup
	s.must(s.h.cloud.DB().C("externalService").Upsert(s.ctx, es.ID, es))

	enqueueTurn(s, key, "startup-budget")
	runTurnStep(s, r)
	if a.createBudget < startup.Duration() {
		t.Fatalf("cluster create had %s left; want at least %s", a.createBudget, startup.Duration())
	}
}

// Starts that wait for their sandboxes leave a worker for a turn that has ended, and give their places back.
func TestCodingRunnerStartsLeaveAWorkerForLooks(t *testing.T) {
	s, r, key := newCodingRunSite(t)
	turnGitHub(t)
	a := newTurnCluster(s)
	store, db := s.h.coding.store, s.h.cloud.DB()
	r.Workers, r.Poll = 4, 20*time.Millisecond
	ended := enqueueTurn(s, key, "ended")
	runTurnStep(s, r)

	a.notReady = true
	var waiting []string
	for i := range 4 { // past the limit of one project: more projects do the same
		turn := *ended
		turn.StartKey = fmt.Sprintf("waiting-%d", i)
		s.must(db.WithTx(s.ctx, func(ctx context.Context) error {
			return errors.Join(store.Create(ctx, &turn, []byte("{}"), []byte(codingMark)), s.h.queueCodingTurn(ctx, &turn))
		}))
		waiting = append(waiting, turn.ID)
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: not in time", what)
			}
		}
	}
	due := func(task string) {
		t.Helper()
		_, err := db.Pool.Exec(s.ctx, `UPDATE durable_job SET next_at=clock_timestamp() WHERE state='pending' AND key=$1`, codingJobKey(task, 1))
		s.must(err)
	}
	live := func() int {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.crs)
	}
	ctx, stop := context.WithCancel(s.ctx)
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	defer func() { stop(); <-done }()

	until("three starts beside the turn that ended", func() bool { return live() >= 4 })
	due(ended.ID)
	until("save of the turn that ended", func() bool {
		cur, err := store.Task(s.ctx, "p", ended.ID)
		s.must(err)
		return cur.State == coding.Ready && cur.Change != nil && cur.SandboxID == ""
	})
	until("wait of the fourth start", func() bool {
		return s.count(`SELECT count(*) FROM durable_job WHERE state='pending' AND attempts=0 AND last_error='waiting_to_start'`) == 1
	})
	if n := s.count(`SELECT count(*) FROM coding_tasks WHERE doc->>'state'='queued'`); n != 1 || live() != 3 {
		t.Fatalf("%d turns queued and %d sandboxes; want one turn queued behind three starts", n, live())
	}
	for _, id := range waiting {
		s.do(codingOwner, "POST", codingBase+"/tasks/"+id+"/stop", "", 200)
	}
	a.mu.Lock()
	a.ready()
	a.mu.Unlock()
	until("end of the starts", func() bool {
		return s.count(`SELECT count(*) FROM coding_tasks WHERE doc->>'state'='stopped' AND NOT doc ? 'sandboxId'`) == 4
	})
	until("free places", func() bool { return r.starting.Load() == 0 })
}

// Only the time of failed starts counts against the retries, and a turn that waits for its place keeps no sandbox.
func TestCodingRunnerStartRetries(t *testing.T) {
	s, r, key := newCodingRunSite(t)
	turnGitHub(t)
	a := newTurnCluster(s)
	store := s.h.coding.store
	task := enqueueTurn(s, key, "retries")
	_, err := s.h.cloud.DB().Pool.Exec(s.ctx, `UPDATE durable_job SET created_at=clock_timestamp()-interval '1 hour'`)
	s.must(err)
	look := func() *coding.Task {
		t.Helper()
		runTurnStep(s, r)
		cur, err := store.Task(s.ctx, "p", task.ID)
		s.must(err)
		return cur
	}
	a.failInstall = true
	failed := look()
	if failed.State != coding.Starting || failed.StartSeconds < 10 || failed.SandboxID == "" {
		t.Fatalf("a start that waited an hour got no retry: state=%s reason=%s", failed.State, failed.Reason)
	}
	r.starting.Store(1)
	if cur := look(); cur.State != coding.Starting || cur.StartSeconds != failed.StartSeconds || cur.SandboxID != "" || len(a.crs) != 0 {
		t.Fatalf("the wait for a place cost retry time or kept a sandbox: state=%s seconds=%d live=%d", cur.State, cur.StartSeconds, len(a.crs))
	}
	r.starting.Store(0)
	_, err = store.Change(s.ctx, "p", task.ID, func(_ context.Context, t *coding.Task) error { t.StartSeconds = 295; return nil })
	s.must(err)
	if cur := look(); cur.State != coding.Failed || cur.Reason != "sandbox_failed" || cur.SandboxID != "" || a.starts != 0 {
		t.Fatalf("retries did not end: state=%s reason=%s starts=%d", cur.State, cur.Reason, a.starts)
	}
}

// The repository can be taken away while the sandbox starts or while it is set up. The person who connected it is not the one
// who started the run.
func TestCodingRunnerGrantLostDuringStart(t *testing.T) {
	s, r, key := newCodingRunSite(t)
	turnGitHub(t)
	a := newTurnCluster(s)
	db := s.h.cloud.DB()
	_, err := db.C("organization_members").InsertOne(s.ctx, pgdoc.M{"organizationId": "org", "sub": "linker", "roles": []string{"MEMBER"}})
	s.must(err)
	p, err := s.h.svc.repo.FindByID(s.ctx, "p")
	s.must(err)
	without := *p
	p.Memberships = append(slices.Clone(p.Memberships), Membership{Sub: "linker", Role: RoleOwner})
	generation := func(to string) {
		if ok, err := db.C(ghApps).SetByID(s.ctx, "github-app-agents", pgdoc.M{"generation": to}, nil); err != nil || !ok {
			s.Error(ok, err)
		}
	}
	for i, step := range []string{"wait", "clone"} {
		for name, lose := range map[string]func(){
			"empty selection":  func() { _, err := db.C(codingGrants).DeleteByID(s.ctx, "p"); s.must(err) },
			"linker left":      func() { s.must(db.C("project").Upsert(s.ctx, "p", &without)) },
			"app registration": func() { generation("rotated") },
		} {
			t.Run(name+" at "+step, func(t *testing.T) {
				s.must(db.C("project").Upsert(s.ctx, "p", p))
				generation("g")
				s.grant("p", "linker", 35)
				task := enqueueTurn(s, key, strings.ReplaceAll(name, " ", "-")+"-"+step)
				a.clones, a.starts, a.notReady = 0, 0, step == "wait"
				a.crashAt, a.crash = step, func() { a.ready(); lose() }
				runTurnStep(s, r)
				got, err := s.h.coding.store.Task(s.ctx, "p", task.ID)
				s.must(err)
				if a.crashAt != "" || got.State != coding.Failed || got.Reason != "repository_gone" || got.SandboxID != "" || len(a.crs) != 0 || a.clones != i || a.starts != 0 {
					t.Fatalf("state=%s reason=%s clones=%d starts=%d live=%d", got.State, got.Reason, a.clones, a.starts, len(a.crs))
				}
			})
		}
	}
}

// A scheduled deletion can be cancelled after the sweep of a turn whose job is gone has looked. The turn is over then, and
// nothing of it runs on. What a worker does meanwhile is in TestCodingRunnerKeepsTheResult.
func TestCodingRunnerScheduledDeletionCancelled(t *testing.T) {
	s, r, key := newCodingRunSite(t)
	turnGitHub(t)
	a := newTurnCluster(s)
	a.exit = "running\n"
	task := enqueueTurn(s, key, "scheduled-sweep")
	runTurnStep(s, r)
	p, err := s.h.svc.GetProjectByID(s.ctx, "p")
	s.must(err)
	_, err = s.h.svc.ScheduleDeletion(s.ctx, p, false)
	s.must(err)
	_, err = s.h.cloud.DB().Pool.Exec(s.ctx, `UPDATE durable_job SET state='dead' WHERE key=$1`, codingJobKey(task.ID, 1))
	s.must(err)
	_, err = s.h.coding.store.Change(s.ctx, "p", task.ID, func(_ context.Context, t *coding.Task) error {
		past := time.Now().Add(-11 * time.Minute)
		t.Deadline = &past
		return nil
	})
	s.must(err)
	s.must(r.sweep(s.ctx))
	_, err = s.h.svc.CancelDeletion(s.ctx, "p")
	s.must(err)
	got, err := s.h.coding.store.Task(s.ctx, "p", task.ID)
	s.must(err)
	if got.State != coding.Failed || got.Reason != "interrupted" || got.SandboxID != "" || len(a.crs) != 0 {
		t.Fatalf("state=%s reason=%s sandbox=%q live=%d", got.State, got.Reason, got.SandboxID, len(a.crs))
	}
	path := codingBase + "/tasks/" + task.ID
	s.do(codingOwner, "POST", path+"/messages", `{"turn":1,"text":"more"}`, 200)
	s.do(codingOwner, "POST", path+"/stop", "", 200)
	runTurnStep(s, r) // the job of the message that was stopped
}

func TestCodingRunnerCrashRecovery(t *testing.T) {
	s, r, key := newCodingRunSite(t)
	heads := turnGitHub(t)
	a := newTurnCluster(s)
	for _, step := range []string{"create", "install", "clone", "start", "poll", "diff", "events", "errors", "delete"} {
		t.Run(step, func(t *testing.T) {
			s := &codingSite{T: t, h: s.h, ctx: s.ctx, router: s.router}
			a.site = s
			run := enqueueTurn(s, key, "crash-"+step)
			oldStarts, oldHeads := a.starts, *heads
			work, crash := context.WithCancel(s.ctx)
			defer crash()
			a.crashAt, a.crash = step, crash
			for work.Err() == nil {
				_, err := s.h.cloud.DB().Pool.Exec(s.ctx, `UPDATE durable_job SET next_at=clock_timestamp() WHERE state='pending'`)
				s.must(err)
				did, err := r.RunOnce(work)
				if work.Err() == nil {
					s.must(err)
					if !did {
						t.Fatal("job ended before crash point")
					}
				}
			}
			_, err := s.h.cloud.DB().Pool.Exec(s.ctx, `UPDATE durable_job SET lease_until=clock_timestamp() WHERE state='running'`)
			s.must(err)
			for range 3 {
				cur, err := s.h.coding.store.Task(s.ctx, "p", run.ID)
				s.must(err)
				if cur.State == coding.Ready && cur.SandboxID == "" {
					break
				}
				runTurnStep(s, r)
			}
			cur, err := s.h.coding.store.Task(s.ctx, "p", run.ID)
			s.must(err)
			if cur.State != coding.Ready || cur.SandboxID != "" || cur.TurnMinutes() != 11 || cur.Change == nil || cur.Change.Files != 1 || a.starts-oldStarts != 1 || *heads-oldHeads != 1 || len(a.crs) != 0 {
				t.Fatalf("turn did not finish once after %s: state=%s reason=%s starts=%d live=%d", step, cur.State, cur.Reason, a.starts-oldStarts, len(a.crs))
			}
			answer, err := s.h.coding.store.Text(s.ctx, "p", run.ID, 1, coding.TextAnswer)
			s.must(err)
			tail, err := s.h.coding.store.Text(s.ctx, "p", run.ID, 1, coding.TextError)
			s.must(err)
			if string(answer) != "Answer [removed]" || string(tail) != "Tail [removed]" {
				t.Error("turn outputs were not scrubbed")
			}
			s.do(codingOwner, "DELETE", codingBase+"/tasks/"+run.ID, "", 200)
		})
	}
}

// What happens around a run while it works does not cost the customer its result.
func TestCodingRunnerKeepsTheResult(t *testing.T) {
	s, r, key := newCodingRunSite(t)
	turnGitHub(t)
	a := newTurnCluster(s)
	task := func(id string) *coding.Task {
		t.Helper()
		cur, err := s.h.coding.store.Task(s.ctx, "p", id)
		s.must(err)
		return cur
	}
	saved := func(id string, turn int) {
		t.Helper()
		if cur := task(id); cur.State != coding.Ready || cur.Change == nil || cur.Change.Turn != turn || cur.SandboxID != "" || len(a.crs) != 0 {
			t.Fatalf("result not saved: state=%s reason=%s change=%v live=%d", cur.State, cur.Reason, cur.Change, len(a.crs))
		}
	}
	keyPath := codingBase + "/keys/" + key

	// The key stays until the change is saved: only with it can the change be searched for it.
	run := enqueueTurn(s, key, "key").ID
	s.do(codingOwner, "DELETE", keyPath, "", 409)
	runTurnStep(s, r)
	s.do(codingOwner, "DELETE", keyPath, "", 409)
	spare, err := s.h.coding.store.AddKey(s.ctx, "p", "Spare", "anthropic", codingKeyMark, "owner-p")
	s.must(err)
	s.do(codingOwner, "DELETE", codingBase+"/keys/"+spare.ID, "", 200)
	runTurnStep(s, r)
	saved(run, 1)

	// A turn cut to the provider's limit leaves the next one what was asked for.
	minutes := func(want float64) {
		t.Helper()
		if got := s.do(codingOwner, "GET", codingBase+"/tasks/"+run, "", 200)["minutes"]; got != want {
			t.Fatalf("minutes %v, want %v", got, want)
		}
	}
	minutes(11)
	a.maxTimeout = 3600
	s.do(codingOwner, "POST", codingBase+"/tasks/"+run+"/messages", `{"turn":1,"text":"more `+codingMark+`"}`, 200)
	minutes(30)
	runTurnStep(s, r)
	if left := time.Until(*task(run).Deadline); left < 29*time.Minute || left > 30*time.Minute {
		t.Fatalf("follow-up has %s left, want 30 minutes", left)
	}
	minutes(30)

	// A deletion of the project that is only scheduled can be cancelled. An agent at work is followed to its end meanwhile:
	// its sandbox may be gone before the cancel.
	schedule := func() {
		p, err := s.h.svc.repo.FindByID(s.ctx, "p")
		s.must(err)
		now := time.Now().UTC()
		p.Status, p.StatusBeforeDeletion, p.ScheduledForDeletionAt = StatusScheduledForDeletion, StatusEnabled, &now
		if ok, err := s.h.svc.repo.writeStatus(s.ctx, p, pgdoc.M{}, StatusEnabled, pgdoc.M{}); err != nil || !ok {
			s.Errorf("deletion not scheduled: %v", err)
		}
	}
	cancel := func() {
		t.Helper()
		_, err := s.h.svc.CancelDeletion(s.ctx, "p")
		s.must(err)
	}
	waits := func(state string) {
		t.Helper()
		if n := s.count(`SELECT count(*) FROM durable_job WHERE state='pending' AND attempts=0 AND last_error='project_scheduled'`); n != 1 || task(run).State != state {
			t.Fatalf("%d jobs wait for the project, state %s; want one and %s", n, task(run).State, state)
		}
	}
	starts := a.starts
	schedule()
	a.exit = "running\n"
	runTurnStep(s, r)
	if cur := task(run); cur.State != coding.Working || cur.SandboxID == "" {
		t.Fatalf("running turn not followed: state=%s reason=%s", cur.State, cur.Reason)
	}
	a.exit = "exit 0\n"
	runTurnStep(s, r)
	clear(a.crs) // the sandbox's own timeout
	cancel()
	saved(run, 2)
	answer, err := s.h.coding.store.Text(s.ctx, "p", run, 2, coding.TextAnswer)
	s.must(err)
	if string(answer) != "Answer [removed]" || a.starts != starts {
		t.Fatalf("answer %q after %d more starts", answer, a.starts-starts)
	}

	// A start waits for the cancel, before its sandbox and after it.
	s.do(codingOwner, "POST", codingBase+"/tasks/"+run+"/messages", `{"turn":2,"text":"again `+codingMark+`"}`, 200)
	schedule()
	runTurnStep(s, r)
	waits(coding.Queued)
	cancel()
	a.crashAt, a.crash = "clone", schedule
	runTurnStep(s, r)
	waits(coding.Starting)
	if a.starts != starts {
		t.Fatal("the key went to a sandbox of a project that is being deleted")
	}
	cancel()
	runTurnStep(s, r)
	runTurnStep(s, r)
	saved(run, 3)

	// A stop ends a waiting start at once, and a project that was suspended before stays so for the run.
	for i, held := range []string{StatusEnabled, StatusDisabled} {
		turn := 3 + i
		s.do(codingOwner, "POST", codingBase+"/tasks/"+run+"/messages", fmt.Sprintf(`{"turn":%d,"text":"last %s"}`, turn, codingMark), 200)
		want := ""
		if held == StatusEnabled {
			a.crashAt, a.crash = "clone", schedule
			runTurnStep(s, r)
			s.do(codingOwner, "POST", codingBase+"/tasks/"+run+"/stop", "", 200)
		} else {
			want = "suspended"
			runTurnStep(s, r)
			schedule()
			_, err := s.h.cloud.DB().Pool.Exec(s.ctx, `UPDATE project SET doc=jsonb_set(doc,'{statusBeforeDeletion}',to_jsonb($1::text)) WHERE id='p'`, held)
			s.must(err)
		}
		runTurnStep(s, r)
		if cur := task(run); cur.State != coding.Stopped || cur.Reason != want || cur.SandboxID != "" || len(a.crs) != 0 {
			t.Fatalf("turn %d: state=%s reason=%s live=%d, want it stopped with %q", turn+1, cur.State, cur.Reason, len(a.crs), want)
		}
		cancel()
	}
	s.do(codingOwner, "DELETE", keyPath, "", 200)
}

// A project that leaves ENABLED between the last look at it and the dispatch gets no agent: the key stays here.
func TestCodingRunnerDispatchLosesToTheProject(t *testing.T) {
	s, r, key := newCodingRunSite(t)
	turnGitHub(t)
	a := newTurnCluster(s)
	db, repo := s.h.cloud.DB(), s.h.svc.repo
	lockWait := func(event string) error {
		for waiting, end := 0, time.Now().Add(10*time.Second); waiting == 0; time.Sleep(5 * time.Millisecond) {
			if err := db.Pool.QueryRow(s.ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND wait_event=$1`, event).Scan(&waiting); err != nil {
				return err
			}
			if time.Now().After(end) {
				return fmt.Errorf("the start does not wait for the lock (%s)", event)
			}
		}
		return nil
	}
	// start runs the first step of a turn that waits for a transaction that gives the project status: with its last look at
	// the repository grant, or else with the dispatch.
	start := func(status string, atGrant bool) string {
		t.Helper()
		run := enqueueTurn(s, key, fmt.Sprint(status, atGrant)).ID
		done := make(chan error, 1)
		a.crashAt, a.crash = "clone", func() {
			// The look at the key comes between the two. Holding it back lets the grant pass first.
			keys, err := db.Pool.Begin(s.ctx)
			if err == nil && !atGrant {
				_, err = keys.Exec(s.ctx, `LOCK TABLE coding_keys`)
			}
			if err != nil {
				done <- err
				return
			}
			locked := make(chan struct{})
			go func() {
				var once sync.Once
				release := func() { once.Do(func() { close(locked) }) }
				defer release()
				defer func() { _ = keys.Rollback(s.ctx) }()
				if !atGrant {
					release()
					if err := lockWait("relation"); err != nil {
						done <- err
						return
					}
				}
				done <- db.WithTx(s.ctx, func(ctx context.Context) error {
					p, err := repo.findForUpdate(ctx, "p")
					if err != nil {
						return err
					}
					release()
					if err := keys.Rollback(s.ctx); err != nil {
						return err
					}
					if err := lockWait("transactionid"); err != nil {
						return err
					}
					now := time.Now().UTC()
					p.Status = status
					if status == StatusScheduledForDeletion {
						p.StatusBeforeDeletion, p.ScheduledForDeletionAt = StatusEnabled, &now
					}
					ok, err := repo.writeStatus(ctx, p, pgdoc.M{}, StatusEnabled, pgdoc.M{})
					if err == nil && !ok {
						err = errors.New("project status not written")
					}
					return err
				})
			}()
			<-locked
		}
		runTurnStep(s, r)
		s.must(<-done)
		return run
	}
	check := func(run, state, reason string, starts int) {
		t.Helper()
		cur, err := s.h.coding.store.Task(s.ctx, "p", run)
		s.must(err)
		if cur.State != state || cur.Reason != reason || cur.Dispatched != (starts > 0) || a.starts != starts {
			t.Fatalf("state=%s reason=%s dispatched=%v starts=%d, want %s, %q and %d starts", cur.State, cur.Reason, cur.Dispatched, a.starts, state, reason, starts)
		}
	}

	run := start(StatusDisabled, false)
	check(run, coding.Starting, "", 0)
	runTurnStep(s, r)
	check(run, coding.Stopped, "suspended", 0)
	_, err := repo.EnableIfDisabled(s.ctx, &Project{ID: "p"}, false)
	s.must(err)

	for _, atGrant := range []bool{true, false} {
		a.starts = 0
		run = start(StatusScheduledForDeletion, atGrant)
		check(run, coding.Starting, "", 0)
		runTurnStep(s, r)
		check(run, coding.Starting, "", 0)
		_, err = s.h.svc.CancelDeletion(s.ctx, "p")
		s.must(err)
		runTurnStep(s, r)
		check(run, coding.Working, "", 1)
		runTurnStep(s, r)
		check(run, coding.Ready, "", 1)
	}
}

func TestCodingRunnerStopFollowAndSweep(t *testing.T) {
	s, r, key := newCodingRunSite(t)
	turnGitHub(t)
	a := newTurnCluster(s)
	run := enqueueTurn(s, key, "first")
	agent, _ := coding.AgentByID(run.Agent)
	shadow := sandboxTemplateDoc{ID: "shadow", ProjectID: "p", ServiceID: "svc", Name: agent.Template,
		Tags: map[string]string{"latest": "shadow-build"}, Builds: []templateBuild{{BuildID: "shadow-build", Status: sandbox.BuildReady, Image: "project-template"}}}
	s.must(s.h.sbTemplates.Upsert(s.ctx, shadow.ID, &shadow))
	off := &CodingRunner{Handler: &Handler{}, Jobs: r.Jobs}
	if did, err := off.RunOnce(s.ctx); did || err != nil {
		t.Fatal("disabled runner claimed a turn")
	}
	var group sync.WaitGroup
	for range 2 {
		group.Go(func() {
			if _, err := r.RunOnce(s.ctx); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if a.starts != 1 {
		t.Fatalf("concurrent workers started turn %d times", a.starts)
	}
	working, err := s.h.coding.store.Task(s.ctx, "p", run.ID)
	s.must(err)
	row, err := s.h.cloud.FindByServiceIDAndExternalID(s.ctx, "svc", working.SandboxID)
	s.must(err)
	if row == nil || row.Type != cloud.TypeSandbox || row.Data["publicTraffic"] != false || row.Data["runningSince"] == nil || !codingSandboxMatches(row.Data, working) {
		t.Fatal("missing ordinary billable sandbox row")
	}
	if row.Data["image"] != "c" {
		t.Fatal("turn did not use the built-in template")
	}
	for _, cr := range a.crs {
		raw, _ := json.Marshal(cr)
		if coding.Contains(raw, codingKeyMark, turnGitToken, codingMark) {
			t.Error("private input in cluster object")
		}
	}
	other := sandbox.NewSandboxID()
	a.crs[other] = runtimeCopy(a.crs[working.SandboxID])
	a.crs[other]["metadata"].(map[string]any)["name"] = other // identical customer-set marker
	a.failDelete = true
	runTurnStep(s, r)
	cur, err := s.h.coding.store.Task(s.ctx, "p", run.ID)
	s.must(err)
	if cur.State != coding.Ready || cur.Change == nil || cur.SandboxID == "" {
		t.Fatal("result should survive pending deletion")
	}
	a.failDelete = false
	runTurnStep(s, r)
	row, err = s.h.cloud.FindByServiceIDAndExternalID(s.ctx, "svc", working.SandboxID)
	s.must(err)
	if row == nil || row.Data["status"] != sandbox.StatusDeleted || row.Data["endedAt"] == nil {
		t.Fatal("ordinary sandbox bill did not end")
	}
	bill, err := billingresource.NewSandboxProvider().GetBillingInformation(s.ctx, billingapi.BillingContext{}, row)
	s.must(err)
	if len(bill) != 1 || bill[0].ResourceType != "sandbox" || bill[0].DeletedAt == nil || bill[0].DeletedAt.Sub(*row.Info.CreatedAt) != time.Minute {
		t.Fatal("short turn was not metered as one ordinary sandbox minute")
	}
	if a.crs[other] == nil {
		t.Fatal("customer sandbox with matching metadata was deleted")
	}

	s.do(codingOwner, "POST", codingBase+"/tasks/"+run.ID+"/messages", `{"turn":1,"text":"`+codingMark+` more"}`, 200)
	a.exit = "running\n"
	runTurnStep(s, r)
	s.do(codingOwner, "POST", codingBase+"/tasks/"+run.ID+"/stop", "", 200)
	runTurnStep(s, r)
	a.diff = turnPatch(t, codingKeyMark)
	runTurnStep(s, r)
	cur, err = s.h.coding.store.Task(s.ctx, "p", run.ID)
	s.must(err)
	if cur.State != coding.Stopped || cur.Reason != "secret" || cur.Change == nil || cur.Change.Turn != 1 || cur.SandboxID != "" || a.appliesPatch != 1 || a.stops != 1 {
		t.Fatalf("follow-up did not preserve prior change on stop/refusal: %s %s", cur.State, cur.Reason)
	}

	s.do(codingOwner, "POST", codingBase+"/tasks/"+run.ID+"/messages", `{"turn":2,"text":"retry `+codingMark+`"}`, 200)
	a.failApply = true
	runTurnStep(s, r)
	cur, err = s.h.coding.store.Task(s.ctx, "p", run.ID)
	s.must(err)
	if cur.State != coding.Failed || cur.Reason != "patch_conflict" || cur.Change == nil || cur.Change.Turn != 1 || cur.SandboxID != "" {
		t.Fatal("unapplicable patch did not fail the new turn without replacing the old change")
	}
	a.failApply = false

	old := enqueueTurn(s, key, "old")
	_, err = s.h.cloud.DB().Pool.Exec(s.ctx, `UPDATE durable_job SET state='dead' WHERE kind=$1 AND key=$2`, durablejobs.CodingTurn, codingJobKey(old.ID, 1))
	s.must(err)
	_, err = s.h.cloud.DB().Pool.Exec(s.ctx, `UPDATE coding_tasks SET doc=jsonb_set(doc,'{updatedAt}',to_jsonb($2::text)) WHERE id=$1`, old.ID, time.Now().Add(-31*time.Minute).UTC().Format(time.RFC3339))
	s.must(err)
	s.must(r.sweep(s.ctx))
	cur, err = s.h.coding.store.Task(s.ctx, "p", old.ID)
	s.must(err)
	if cur.State != coding.Failed || cur.Reason != "interrupted" {
		t.Fatalf("orphaned turn not swept: %s %s", cur.State, cur.Reason)
	}

	db := s.h.cloud.DB()
	for _, reason := range []string{"stopped", "branch_gone", "repository_gone", "template_gone", "key_gone", "no_room", "quota", "sandbox_ended", "time_limit", "start_lost", "agent_failed", "permission_lost", "coding_disabled", "suspended", "deletion", "lease_lost"} {
		t.Run(reason, func(t *testing.T) {
			s := &codingSite{T: t, h: s.h, ctx: s.ctx, router: s.router}
			a.site = s
			a.diff, a.exit = turnPatch(t, "kept"), "exit 0\n"
			task := enqueueTurn(s, key, "test-"+reason)
			p, err := s.h.svc.repo.FindByID(s.ctx, "p")
			s.must(err)
			oldProject := *p
			t.Cleanup(func() { s.must(db.C("project").Upsert(s.ctx, "p", &oldProject)) })
			change := func(fn func(t *coding.Task)) {
				var err error
				task, err = s.h.coding.store.Change(s.ctx, "p", task.ID, func(_ context.Context, t *coding.Task) error { fn(t); return nil })
				s.must(err)
			}
			wantState, wantReason := coding.Failed, reason
			switch reason {
			case "stopped":
				s.do(codingOwner, "POST", codingBase+"/tasks/"+task.ID+"/stop", "", 200)
				wantState, wantReason = coding.Stopped, ""
			case "branch_gone":
				change(func(t *coding.Task) { t.Branch = "gone" })
			case "repository_gone":
				change(func(t *coding.Task) { t.RepositoryID = 99 })
			case "template_gone":
				change(func(t *coding.Task) { t.Agent = "unknown" })
			case "key_gone":
				change(func(t *coding.Task) { t.KeyID = "gone" })
			case "no_room":
				nodes := a.nodes
				a.nodes = []map[string]any{}
				t.Cleanup(func() { a.nodes = nodes })
			case "quota":
				p.Quota = map[string]any{"sandboxes": 0}
				s.must(db.C("project").Upsert(s.ctx, "p", p))
			case "lease_lost":
				a.crashAt = "install"
				a.crash = func() {
					_, err := db.Pool.Exec(s.ctx, `UPDATE durable_job SET lease_until=clock_timestamp() WHERE kind=$1 AND key=$2`, durablejobs.CodingTurn, codingJobKey(task.ID, task.Turn))
					s.must(err)
				}
				starts := a.starts
				if did, err := r.RunOnce(s.ctx); !did || !errors.Is(err, durablejobs.ErrLeaseLost) || a.starts != starts {
					t.Fatalf("stale worker started or kept its lease: claimed=%v err=%v", did, err)
				}
				runTurnStep(s, r)
				wantState, wantReason = coding.Ready, ""
			default:
				runTurnStep(s, r)
				change(func(*coding.Task) {}) // load the allocated sandbox ID
				switch reason {
				case "sandbox_ended":
					delete(a.crs, task.SandboxID)
				case "time_limit", "start_lost":
					change(func(t *coding.Task) { past := time.Now().Add(-time.Second); t.Deadline = &past })
					a.exit = "running\n"
					if reason == "start_lost" {
						a.exit = "none\n"
					} else {
						runTurnStep(s, r) // signal stop before saving
					}
				case "agent_failed":
					a.exit = "exit 1\n"
				case "coding_disabled":
					links := s.h.codingLinks
					off := *links
					off.projects, off.all = map[string]bool{"foreign": true}, false
					s.h.codingLinks = &off
					t.Cleanup(func() { s.h.codingLinks = links })
					wantState = coding.Stopped
				case "permission_lost":
					change(func(t *coding.Task) { t.StartedBy = "removed-person" })
					wantState = coding.Stopped
				case "suspended":
					p.Status = StatusDisabled
					s.must(db.C("project").Upsert(s.ctx, "p", p))
					_, err := s.h.DeleteProjectSandboxes(s.ctx, p)
					s.must(err)
					wantState = coding.Stopped
				case "deletion":
					p.Status = StatusDeleteInProgress
					s.must(db.C("project").Upsert(s.ctx, "p", p))
					wantState, wantReason = coding.Working, "" // teardown, not the worker, owns cleanup
				}
			}
			runTurnStep(s, r)
			got, err := s.h.coding.store.Task(s.ctx, "p", task.ID)
			s.must(err)
			if got.State != wantState || got.Reason != wantReason || (got.SandboxID != "") != (reason == "deletion") {
				t.Fatalf("state=%s reason=%s sandbox=%v; want state=%s reason=%s", got.State, got.Reason, got.SandboxID != "", wantState, wantReason)
			}
			if reason == "agent_failed" || reason == "lease_lost" { // the end of the error output is there for a failed turn only
				shown, _ := s.do(codingOwner, "GET", codingBase+"/tasks/"+task.ID, "", 200)["error"].(string)
				if want := map[string]string{"agent_failed": "Tail [removed]"}[reason]; shown != want {
					t.Errorf("error output = %q, want %q", shown, want)
				}
			}
			if reason == "deletion" {
				if a.crs[got.SandboxID] == nil {
					t.Fatal("turn worker removed a sandbox owned by project teardown")
				}
				s.must(db.C("project").Upsert(s.ctx, "p", &oldProject))
				_, err = s.h.DeleteProjectSandboxes(s.ctx, &oldProject)
				s.must(err)
				change(func(t *coding.Task) { t.State, t.SandboxID = coding.Stopped, "" })
			}
		})
	}
}
