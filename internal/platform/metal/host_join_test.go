package metal_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// fakeCluster is the Proxmox cluster that the new node joins.
type fakeCluster struct {
	mu      sync.Mutex
	members map[string]string // address by name
	offline map[string]bool
	quorate int
	tables  int    // nftables of the host firewall
	store   int    // tank is active
	guests  []any  // rows of the VM list
	fail    string // the path that does not answer
}

func (f *fakeCluster) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeCluster) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	if r.Method != http.MethodGet || path == f.fail {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"message":%q}`, bmcPassword)
		return
	}
	rows := []any{}
	switch {
	case path == "/cluster/status":
		rows = append(rows, map[string]any{"type": "cluster", "name": "c", "quorate": f.quorate})
		for name, ip := range f.members {
			online := 1
			if f.offline[name] {
				online = 0
			}
			rows = append(rows, map[string]any{"type": "node", "name": name, "ip": ip, "online": online})
		}
	case path == "/nodes":
		for name := range f.members {
			rows = append(rows, map[string]any{"node": name, "status": "online"})
		}
	case path == "/cluster/resources" && r.URL.Query().Get("type") == "vm":
		rows = append(rows, f.guests...)
	case path == "/nodes/new-node/firewall/options":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"nftables": f.tables}})
		return
	case path == "/nodes/new-node/storage":
		rows = append(rows, map[string]any{"storage": "local", "active": 1}, map[string]any{"storage": "tank", "active": f.store})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
}

type joinBench struct {
	*bench
	in      metal.NewHost
	cluster *fakeCluster
	svc     *metal.HostService
	es      *externalservice.ExternalService
	gated   *pve.Client // as placement has it
	tests   atomic.Int32
}

// newJoinBench has a checked host. Its tests pass at once.
func newJoinBench(t *testing.T) *joinBench {
	t.Helper()
	b, in, _ := hostBench(t)
	submitHost(t, b, in)
	b.drain()
	return hostClusterBench(t, b, in)
}

func hostClusterBench(t *testing.T, b *bench, in metal.NewHost) *joinBench {
	t.Helper()
	j := &joinBench{bench: b, in: in, cluster: &fakeCluster{members: map[string]string{"member": "198.51.100.2"}, offline: map[string]bool{}, quorate: 1, tables: 1, store: 1,
		guests: []any{map[string]any{"type": "qemu", "node": "new-node", "vmid": 9200, "template": 1, "pool": pve.TemplatePool}, map[string]any{"type": "qemu", "node": "member", "vmid": 100}}}}
	srv := httptest.NewServer(http.HandlerFunc(j.cluster.serve))
	t.Cleanup(srv.Close)
	conf := pve.Config{APIURL: srv.URL, TokenID: "portal@pve!portal", Secret: "s"}
	open, err := pve.New(conf)
	if err != nil {
		t.Fatal(err)
	}
	conf.ClosedNodes = func(ctx context.Context) ([]string, error) { return b.store.ClosedNodes(ctx, "pve") }
	if j.gated, err = pve.New(conf); err != nil {
		t.Fatal(err)
	}
	j.es = &externalservice.ExternalService{ID: "pve", Config: map[string]any{"storageProfiles": map[string]any{"std": map[string]any{"storages": map[string]any{"*": "tank"}}}}}
	j.svc = &metal.HostService{Runner: b.runner,
		Provider: func(context.Context, string) (*externalservice.ExternalService, *pve.Client, error) {
			return j.es, open, nil
		},
		RunTest: func(_ context.Context, _ metal.Host, save func(metal.HostTest) error) {
			j.tests.Add(1)
			if err := save(metal.HostTest{State: "running", Step: "cloning"}); err != nil {
				return
			}
			_ = save(metal.HostTest{State: "passed", Message: "reached"})
		}}
	return j
}

// put sets the host by hand, as the steps before would leave it. step is that of an open job, "" = none.
func (j *joinBench) put(state metal.HostState, closed bool, step string) {
	j.t.Helper()
	j.exec(`UPDATE metal_hosts SET state=$2,closed=$3,reason='old',installed_at=CASE WHEN $2 IN ('checking','checked','installing') THEN NULL ELSE now() END,
joined_at=now()-interval '1 hour',test=NULL,opened_at=NULL WHERE machine_id=$1`, j.m.ID, state, closed)
	j.exec(`UPDATE metal_maintenance SET ended_at=CASE WHEN $2='' THEN now() END,progress=jsonb_set(progress,'{step}',to_jsonb($2::text)) WHERE machine_id=$1`, j.m.ID, step)
	if state == metal.HostTested || state == metal.HostOpen || state == metal.HostTesting {
		j.exec(`UPDATE metal_hosts SET test=jsonb_build_object('state',CASE WHEN state='testing' THEN 'running' ELSE 'passed' END,'started_at',clock_timestamp()) WHERE machine_id=$1`, j.m.ID)
	}
}

func (j *joinBench) joined() {
	j.cluster.set(func() { j.cluster.members["new-node"] = j.in.Address })
}

func (j *joinBench) now(want metal.HostState, closed bool) metal.Host {
	j.t.Helper()
	h := readHost(j.t, j.bench)
	if h.State != want || h.Closed != closed {
		j.t.Fatalf("host is %s, closed %t, %q; want %s, %t", h.State, h.Closed, h.Reason, want, closed)
	}
	return h
}

func (j *joinBench) ended() metal.Host {
	j.t.Helper()
	for range 500 {
		if h := readHost(j.t, j.bench); h.State != metal.HostTesting {
			return h
		}
		time.Sleep(5 * time.Millisecond)
	}
	j.t.Fatal("the test does not end")
	return metal.Host{}
}

func (j *joinBench) places() []string {
	j.t.Helper()
	nodes, err := j.gated.Nodes(j.ctx)
	if err != nil {
		j.t.Fatal(err)
	}
	var out []string
	for _, n := range nodes {
		out = append(out, n.Node)
	}
	slices.Sort(out)
	return out
}

func TestHostActionsStayWithTheirSite(t *testing.T) {
	j := newJoinBench(t)
	j.put(metal.HostTesting, true, "")
	j.exec(`UPDATE metal_hosts SET test=jsonb_set(test,'{started_at}',to_jsonb(now()-interval '1 hour'))`)
	j.runner.Wiring.Site = "other-site" // same provider, different engine
	if list, err := j.svc.Hosts(j.ctx, "", 10); err != nil || len(list) != 0 {
		t.Fatalf("another site's list: %v, %v", list, err)
	}
	if _, err := j.svc.Host(j.ctx, j.m.ID); !errors.Is(err, metal.ErrNotFound) {
		t.Fatalf("read another site's server: %v", err)
	}
	j.now(metal.HostTesting, true) // reading the other site must not expire this test
	j.put(metal.HostChecked, false, "")
	if _, err := j.runner.RecheckHost(j.ctx, j.m.ID, "operator"); !errors.Is(err, metal.ErrNotFound) {
		t.Fatalf("rechecked on a different engine: %v", err)
	}
	if _, err := j.svc.Cancel(j.ctx, j.m.ID); !errors.Is(err, metal.ErrNotFound) {
		t.Fatalf("cancelled on a different engine: %v", err)
	}
	j.now(metal.HostChecked, false)
}

func TestHostJoinsAndOpens(t *testing.T) {
	j := newJoinBench(t)
	j.exec(`UPDATE metal_hosts SET state='installed',installed_at=now()`)
	hidden := func(when string) {
		t.Helper()
		if got := j.places(); !slices.Equal(got, []string{"member"}) {
			t.Fatalf("%s: placement sees %v", when, got)
		}
		if id, err := j.store.BlockingProvider(j.ctx, "pve"); err != nil || id != j.m.ID {
			t.Fatalf("%s: the provider can be deleted: %q, %v", when, id, err)
		}
	}
	for range 2 { // before the node is there
		h, err := j.svc.Join(j.ctx, j.m.ID)
		if err != nil || h.State != metal.HostJoining || !h.Closed || h.JoinedAt != nil {
			t.Fatalf("join: %+v, %v", h, err)
		}
	}
	if closed, err := j.store.ClosedNodes(j.ctx, "pve"); err != nil || !slices.Equal(closed, []string{"new-node"}) {
		t.Fatalf("closed: %v, %v", closed, err)
	}
	if _, err := j.svc.Test(j.ctx, j.m.ID); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "not a member") {
		t.Fatalf("tested a node that is not there: %v", err)
	}
	j.joined()
	hidden("joined")
	if h, err := j.svc.Join(j.ctx, j.m.ID); err != nil || h.State != metal.HostJoining { // the joiner was cut off
		t.Fatalf("join again: %+v, %v", h, err)
	}
	pass := make(chan struct{})
	run := j.svc.RunTest
	j.svc.RunTest = func(ctx context.Context, h metal.Host, save func(metal.HostTest) error) { <-pass; run(ctx, h, save) }
	first, err := j.svc.Test(j.ctx, j.m.ID)
	if err != nil || first.State != metal.HostTesting || first.JoinedAt == nil || first.Test == nil || first.Test.State != "running" || first.Test.StartedAt.IsZero() {
		t.Fatalf("test: %+v, %v", first, err)
	}
	if h, err := j.svc.Test(j.ctx, j.m.ID); err != nil || h.State != metal.HostTesting || !h.Test.StartedAt.Equal(first.Test.StartedAt) {
		t.Fatalf("second test call: %+v, %v", h, err)
	}
	hidden("testing")
	close(pass)
	if h := j.ended(); h.State != metal.HostTested || h.Test.State != "passed" || j.tests.Load() != 1 {
		t.Fatalf("tested: %+v, %d tests", h, j.tests.Load())
	}
	hidden("tested")
	if _, err := j.svc.Test(j.ctx, j.m.ID); err != nil {
		t.Fatal(err)
	}
	if h := j.ended(); !h.JoinedAt.Equal(*first.JoinedAt) || !h.Test.StartedAt.After(first.Test.StartedAt) {
		t.Fatalf("another test: %+v", h)
	}
	h, err := j.svc.Open(j.ctx, j.m.ID)
	if err != nil || h.State != metal.HostOpen || h.Closed || h.OpenedAt == nil {
		t.Fatalf("open: %+v, %v", h, err)
	}
	if got := j.places(); !slices.Equal(got, []string{"member", "new-node"}) {
		t.Fatalf("placement after opening: %v", got)
	}
	if again, err := j.svc.Open(j.ctx, j.m.ID); err != nil || !again.OpenedAt.Equal(*h.OpenedAt) {
		t.Fatalf("second open: %+v, %v", again, err)
	}
	if id, err := j.store.BlockingProvider(j.ctx, "pve"); err != nil || id != "" {
		t.Fatalf("an open node holds the provider: %q, %v", id, err)
	}
}

// Every call from every state: what it leads to, or a conflict that changes nothing.
func TestHostCallsFromEveryState(t *testing.T) {
	j := newJoinBench(t)
	j.joined()
	calls := map[string]func() (metal.Host, error){
		"join":   func() (metal.Host, error) { return j.svc.Join(j.ctx, j.m.ID) },
		"test":   func() (metal.Host, error) { return j.svc.Test(j.ctx, j.m.ID) },
		"open":   func() (metal.Host, error) { return j.svc.Open(j.ctx, j.m.ID) },
		"stop":   func() (metal.Host, error) { return j.svc.Stop(j.ctx, j.m.ID, "apt failed") },
		"retry":  func() (metal.Host, error) { return j.svc.Retry(j.ctx, j.m.ID, "operator") },
		"cancel": func() (metal.Host, error) { return j.svc.Cancel(j.ctx, j.m.ID) },
	}
	for _, tc := range []struct {
		state  metal.HostState
		closed bool
		step   string
		dead   bool
		want   map[string]metal.HostState
	}{
		{state: metal.HostChecking, step: "host_enroll"},
		{state: metal.HostChecked, want: map[string]metal.HostState{"cancel": metal.HostCancelled}},
		{state: metal.HostInstalling, step: "host_install_run"},
		{state: metal.HostInstalled, closed: true, want: map[string]metal.HostState{"join": metal.HostJoining, "cancel": metal.HostCancelled}},
		{state: metal.HostJoining, closed: true, want: map[string]metal.HostState{"join": metal.HostJoining, "test": metal.HostTesting, "stop": metal.HostStopped}},
		{state: metal.HostTesting, closed: true, want: map[string]metal.HostState{"test": metal.HostTesting}},
		{state: metal.HostTesting, closed: true, dead: true, want: map[string]metal.HostState{"test": metal.HostTesting, "retry": metal.HostJoining, "cancel": metal.HostCancelled}},
		{state: metal.HostTested, closed: true, want: map[string]metal.HostState{"test": metal.HostTesting, "open": metal.HostOpen, "stop": metal.HostStopped, "cancel": metal.HostCancelled}},
		{state: metal.HostOpen, want: map[string]metal.HostState{"open": metal.HostOpen, "cancel": metal.HostCancelled}},
		{state: metal.HostStopped, closed: true, want: map[string]metal.HostState{"retry": metal.HostJoining, "cancel": metal.HostCancelled}},
		{state: metal.HostStopped, step: "quarantined", want: map[string]metal.HostState{"retry": metal.HostInstalled, "cancel": metal.HostCancelled}},
		{state: metal.HostStopped, step: "quarantine_isolate", want: map[string]metal.HostState{"retry": metal.HostInstalled}},
		{state: metal.HostCancelled, want: map[string]metal.HostState{"cancel": metal.HostCancelled}},
	} {
		for _, call := range slices.Sorted(maps.Keys(calls)) {
			j.put(tc.state, tc.closed, tc.step)
			if tc.dead {
				j.exec(`UPDATE metal_hosts SET test=jsonb_set(test,'{started_at}',to_jsonb(now()-interval '13 minutes'))`)
			}
			h, err := calls[call]()
			what := fmt.Sprintf("%s from %s (closed %t, step %q, dead %t)", call, tc.state, tc.closed, tc.step, tc.dead)
			want, ok := tc.want[call]
			if !ok {
				left := tc.state
				if tc.dead {
					left = metal.HostStopped
				}
				if now := readHost(t, j.bench); !errors.Is(err, metal.ErrConflict) || now.State != left || now.Closed != tc.closed {
					t.Errorf("%s: %v, left %s closed %t", what, err, now.State, now.Closed)
				}
				continue
			}
			if closed := tc.closed && want != metal.HostOpen && want != metal.HostCancelled; err != nil || h.State != want || h.Closed != closed {
				t.Errorf("%s: %s closed %t, %v", what, h.State, h.Closed, err)
			}
			if want == metal.HostTesting && (tc.state != metal.HostTesting || tc.dead) {
				j.ended()
			}
			if want == metal.HostStopped && h.Reason != "apt failed" || want == metal.HostJoining && call == "retry" && h.Reason != "" {
				t.Errorf("%s: reason %q", what, h.Reason)
			}
		}
	}
	// Before the installation a retry is a new check.
	j.put(metal.HostStopped, false, "")
	j.exec(`UPDATE metal_hosts SET installed_at=NULL`)
	if h, err := j.svc.Retry(j.ctx, j.m.ID, "operator"); err != nil || h.State != metal.HostChecking || h.Step != "host_enroll" {
		t.Errorf("retry before the installation: %+v, %v", h, err)
	}
	j.put(metal.HostJoining, true, "")
	for _, reason := range []string{"", "  ", "two\nlines", strings.Repeat("é", 501), "\xff"} {
		if _, err := j.svc.Stop(j.ctx, j.m.ID, reason); !errors.Is(err, metal.ErrInvalid) {
			t.Errorf("reason %q: %v", reason, err)
		}
	}
	if h, err := j.svc.Stop(j.ctx, j.m.ID, strings.Repeat("é", 500)); err != nil || h.State != metal.HostStopped {
		t.Errorf("a reason of 500 characters: %v", err)
	}
	for name, call := range calls {
		j.put(metal.HostTested, true, "")
		j.exec(`UPDATE metal_hosts SET service_id='other'`)
		if _, err := call(); !errors.Is(err, metal.ErrNotFound) {
			t.Errorf("%s of another provider's host: %v", name, err)
		}
		j.exec(`UPDATE metal_hosts SET service_id='pve'`)
	}
	j.exec(`UPDATE metal_fence SET closed_at=clock_timestamp(),reason='test'`)
	for name, state := range map[string]metal.HostState{"join": metal.HostInstalled, "test": metal.HostJoining, "open": metal.HostTested, "stop": metal.HostTested, "retry": metal.HostStopped, "cancel": metal.HostStopped} {
		j.put(state, true, "")
		if _, err := calls[name](); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "restored") {
			t.Errorf("%s behind the fence: %v", name, err)
		}
		j.now(state, true)
	}
}

func TestHostJoinLeavesOtherNodesAlone(t *testing.T) {
	j := newJoinBench(t)
	for name, tc := range map[string]struct {
		members map[string]string
		fail    string
		want    string
	}{
		"open member":     {members: map[string]string{"new-node": j.in.Address}, want: "was not joined by this portal"},
		"name taken":      {members: map[string]string{"new-node": "198.51.100.77"}, want: `member "new-node" with address "198.51.100.77"`},
		"name in capital": {members: map[string]string{"NEW-node": j.in.Address}, want: `member "NEW-node"`},
		"address taken":   {members: map[string]string{"other": j.in.Address}, want: `member "other"`},
		"no answer":       {fail: "/cluster/status", want: "could not read the cluster members"},
	} {
		j.cluster.set(func() { j.cluster.members, j.cluster.fail = tc.members, tc.fail })
		j.put(metal.HostInstalled, false, "")
		_, err := j.svc.Join(j.ctx, j.m.ID)
		if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, metal.ErrUnread) != (tc.fail != "") || errors.Is(err, metal.ErrConflict) != (tc.fail == "") || strings.Contains(err.Error(), bmcPassword) {
			t.Errorf("%s: %v", name, err)
		}
		j.now(metal.HostInstalled, false)
	}
}

func TestHostCallsOfTwoReplicas(t *testing.T) {
	j := newJoinBench(t)
	twice := func(call func(context.Context, string) (metal.Host, error), want metal.HostState) {
		t.Helper()
		var group sync.WaitGroup
		for range 8 {
			group.Go(func() {
				if h, err := call(j.ctx, j.m.ID); err != nil || h.State != want {
					t.Errorf("want %s: %s, %v", want, h.State, err)
				}
			})
		}
		group.Wait()
	}
	pass := make(chan struct{})
	run := j.svc.RunTest
	j.svc.RunTest = func(ctx context.Context, h metal.Host, save func(metal.HostTest) error) { <-pass; run(ctx, h, save) }
	j.put(metal.HostInstalled, false, "")
	twice(j.svc.Join, metal.HostJoining)
	j.joined()
	twice(j.svc.Test, metal.HostTesting)
	close(pass)
	if h := j.ended(); h.State != metal.HostTested || j.tests.Load() != 1 {
		t.Fatalf("%d tests: %+v", j.tests.Load(), h)
	}
	twice(j.svc.Open, metal.HostOpen)
}

func TestHostTestResults(t *testing.T) {
	j := newJoinBench(t)
	j.joined()
	for name, tc := range map[string]struct {
		run          func(save func(metal.HostTest) error)
		want, reason string
	}{
		"failed": {func(save func(metal.HostTest) error) {
			_ = save(metal.HostTest{State: "failed", Message: "target closed"})
		}, "failed", "target closed"},
		"leftovers": {func(save func(metal.HostTest) error) {
			_ = save(metal.HostTest{State: "passed", Message: "VM stays", Left: []string{"VM 120"}})
		}, "failed", "VM stays"},
		"no result": {func(save func(metal.HostTest) error) { _ = save(metal.HostTest{State: "running", Step: "x"}) }, "error", "without a result"},
		"panic":     {func(func(metal.HostTest) error) { panic("boom") }, "error", "internal error"},
	} {
		j.put(metal.HostJoining, true, "")
		j.svc.RunTest = func(_ context.Context, _ metal.Host, save func(metal.HostTest) error) { tc.run(save) }
		if _, err := j.svc.Test(j.ctx, j.m.ID); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		h := j.ended()
		if h.State != metal.HostStopped || !h.Closed || h.Test.State != tc.want || !strings.Contains(h.Reason, tc.reason) || name == "leftovers" && len(h.Test.Left) != 1 {
			t.Errorf("%s: %+v %+v", name, h, h.Test)
		}
	}
	for name, change := range map[string]func(){
		"not online": func() { j.cluster.offline["new-node"] = true },
		"no quorum":  func() { j.cluster.quorate = 0 },
	} {
		j.cluster.set(change)
		j.put(metal.HostJoining, true, "")
		if _, err := j.svc.Test(j.ctx, j.m.ID); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
		j.now(metal.HostJoining, true)
		j.cluster.set(func() { j.cluster.offline, j.cluster.quorate = map[string]bool{}, 1 })
	}
}

// The process of a test died. A reader stops the host, a new test call starts again, and nothing that the old one may still
// say counts.
func TestHostTestDiedWithItsProcess(t *testing.T) {
	j := newJoinBench(t)
	j.joined()
	saves := make(chan func(metal.HostTest) error, 2)
	j.svc.RunTest = func(ctx context.Context, _ metal.Host, save func(metal.HostTest) error) {
		saves <- save
		<-j.ctx.Done()
	}
	start := func() func(metal.HostTest) error {
		t.Helper()
		if h, err := j.svc.Test(j.ctx, j.m.ID); err != nil || h.State != metal.HostTesting {
			t.Fatalf("test: %+v, %v", h, err)
		}
		return <-saves
	}
	age := func(d string) {
		j.exec(`UPDATE metal_hosts SET test=jsonb_set(test,'{started_at}',to_jsonb(now()-$1::interval))`, d)
	}
	j.put(metal.HostJoining, true, "")
	old := start()
	age("11 minutes")
	if h, err := j.svc.Host(j.ctx, j.m.ID); err != nil || h.State != metal.HostTesting {
		t.Fatalf("a test within its time: %+v, %v", h, err)
	}
	age("13 minutes")
	second := start()
	if err := old(metal.HostTest{State: "passed"}); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("the old test counts: %v", err)
	}
	j.now(metal.HostTesting, true)
	age("13 minutes")
	j.exec(`UPDATE metal_fence SET closed_at=clock_timestamp()`)
	if h, err := j.svc.Host(j.ctx, j.m.ID); err != nil || h.State != metal.HostTesting {
		t.Fatalf("changed behind the fence: %+v, %v", h, err)
	}
	j.exec(`UPDATE metal_fence SET closed_at=NULL`)
	h, err := j.svc.Host(j.ctx, j.m.ID)
	if err != nil || h.State != metal.HostStopped || !h.Closed || h.Test.State != "error" || !strings.Contains(h.Reason, "restarted while it ran") ||
		len(h.Test.Left) != 1 || !strings.Contains(h.Test.Left[0], "pc-probe-host-"+j.m.ID[:12]) ||
		!strings.Contains(h.Test.Left[0], "Verify ownership before manually removing an untagged VM or a zone") {
		t.Fatalf("dead test: %+v %+v, %v", h, h.Test, err)
	}
	if err := second(metal.HostTest{State: "passed"}); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("a stopped test counts: %v", err)
	}
	j.now(metal.HostStopped, true)
}

func TestHostOpeningChecks(t *testing.T) {
	j := newJoinBench(t)
	guest := func(row map[string]any) func() {
		return func() { j.cluster.guests = []any{row} }
	}
	for _, tc := range []struct {
		name   string
		change func()
		sql    string
		want   string
		unread bool
	}{
		{name: "no member", change: func() { delete(j.cluster.members, "new-node") }, want: "not a member"},
		{name: "other address", change: func() { j.cluster.members["new-node"] = "198.51.100.77" }, want: "198.51.100.77"},
		{name: "offline", change: func() { j.cluster.offline["new-node"] = true }, want: "not online"},
		{name: "no quorum", change: func() { j.cluster.quorate = 0 }, want: "no quorum"},
		{name: "old firewall", change: func() { j.cluster.tables = 0 }, want: "nftables"},
		{name: "store off", change: func() { j.cluster.store = 0 }, want: `"tank"`},
		{name: "no store", change: func() {
			j.es.Config["storageProfiles"] = map[string]any{"std": map[string]any{"storages": map[string]any{"member": "tank"}}}
		}, want: "names no storage"},
		{name: "a VM", change: guest(map[string]any{"type": "qemu", "node": "new-node", "vmid": 101, "pool": pve.TemplatePool}), want: "VMs already: 101"},
		{name: "a container", change: guest(map[string]any{"type": "lxc", "node": "new-node", "vmid": 102}), want: "VMs already: 102"},
		{name: "a foreign template", change: guest(map[string]any{"type": "qemu", "node": "new-node", "vmid": 103, "template": 1}), want: "VMs already: 103"},
		{name: "test failed", sql: `UPDATE metal_hosts SET test=jsonb_set(test,'{state}','"failed"')`, want: "no test passed"},
		{name: "test before the join", sql: `UPDATE metal_hosts SET joined_at=clock_timestamp()+interval '1 minute'`, want: "no test passed"},
		{name: "members unread", change: func() { j.cluster.fail = "/cluster/status" }, want: "cluster members", unread: true},
		{name: "firewall unread", change: func() { j.cluster.fail = "/nodes/new-node/firewall/options" }, want: "host firewall", unread: true},
		{name: "storages unread", change: func() { j.cluster.fail = "/nodes/new-node/storage" }, want: "storages", unread: true},
		{name: "VMs unread", change: func() { j.cluster.fail = "/cluster/resources" }, want: "VMs", unread: true},
		{name: "all at once", change: func() { j.cluster.quorate, j.cluster.tables, j.cluster.fail = 0, 0, "/cluster/resources" }, want: "no quorum; the host firewall is not the nftables one (Node > Firewall > Options, nftables: 1); could not read the VMs"},
	} {
		profiles := j.es.Config["storageProfiles"]
		j.joined()
		j.put(metal.HostTested, true, "")
		if tc.sql != "" {
			j.exec(tc.sql)
		}
		if tc.change != nil {
			j.cluster.set(tc.change)
		}
		_, err := j.svc.Open(j.ctx, j.m.ID)
		if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, metal.ErrUnread) != tc.unread || errors.Is(err, metal.ErrConflict) == tc.unread || strings.Contains(err.Error(), bmcPassword) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if h := readHost(t, j.bench); h.State != metal.HostTested || !h.Closed {
			t.Errorf("%s: %s, closed %t", tc.name, h.State, h.Closed)
		}
		j.cluster.set(func() {
			j.cluster.offline, j.cluster.quorate, j.cluster.tables, j.cluster.store, j.cluster.guests, j.cluster.fail = map[string]bool{}, 1, 1, 1, nil, ""
		})
		j.es.Config["storageProfiles"] = profiles
	}
	// A provider without storage profiles places disks on the store of the template.
	j.put(metal.HostTested, true, "")
	j.cluster.set(func() { j.cluster.store = 0 })
	delete(j.es.Config, "storageProfiles")
	if h, err := j.svc.Open(j.ctx, j.m.ID); err != nil || h.State != metal.HostOpen {
		t.Errorf("without storage profiles: %+v, %v", h, err)
	}
}

func TestHostCancelAndEnrollAgain(t *testing.T) {
	j := newJoinBench(t)
	free := j.runner.Fleet
	refused := func(when string, unread bool, want string) {
		t.Helper()
		_, err := j.svc.Cancel(j.ctx, j.m.ID)
		if err == nil || !strings.Contains(err.Error(), want) || errors.Is(err, metal.ErrUnread) != unread {
			t.Fatalf("%s: %v", when, err)
		}
		j.now(metal.HostStopped, true)
		if j.engine.node == nil {
			t.Fatalf("%s: the engine's record is gone", when)
		}
	}
	j.put(metal.HostStopped, true, "quarantined")
	j.exec(`UPDATE metal_hosts SET root_hash='hash'`)
	member := metal.Member{ServiceID: "pve", Node: "new-node", Address: "198.51.100.77"}
	j.runner.Fleet = append(free.(testFleet), member)
	refused("a member by name", false, "make remove-node")
	member = metal.Member{ServiceID: "other", Node: "elsewhere", Address: j.in.Address}
	j.runner.Fleet = append(free.(testFleet), member)
	refused("a member by address", false, "make remove-node")
	j.runner.Fleet = brokenFleet{}
	refused("an unreadable provider", true, `provider "other": could not read`)
	j.runner.Fleet = free
	j.engine.away = true
	refused("no engine", true, "Try again")
	j.engine.away = false
	j.engine.node["name"] = "changed"
	refused("a changed record", false, "was changed")
	j.engine.node["name"] = "metal-" + j.m.ID

	h, err := j.svc.Cancel(j.ctx, j.m.ID)
	if err != nil || h.State != metal.HostCancelled || h.Closed || !strings.Contains(h.Reason, "power of the server was not touched") || h.Step != "" || j.engine.node != nil {
		t.Fatalf("cancel: %+v, %v", h, err)
	}
	if slices.ContainsFunc(j.engine.calls, func(c string) bool { return strings.Contains(c, "power") }) {
		t.Fatalf("power request: %v", j.engine.calls)
	}
	var left int
	if err := j.db.Pool.QueryRow(j.ctx, `SELECT (SELECT count(*) FROM metal_machine_disks WHERE machine_id=$1)+(SELECT count(*) FROM metal_maintenance WHERE machine_id=$1 AND ended_at IS NULL)
+(SELECT count(*) FROM metal_machines WHERE id=$1 AND (stock_state<>'retired' OR bmc_address||bmc_username||bmc_secret<>''))+(SELECT count(*) FROM metal_hosts WHERE machine_id=$1 AND root_hash<>'')`, j.m.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d records left, %v", left, err)
	}
	if id, err := j.store.BlockingProvider(j.ctx, "pve"); err != nil || id != "" {
		t.Fatalf("the provider is held: %q, %v", id, err)
	}
	cancelled := j.m.ID
	submitHost(t, j.bench, j.in)
	j.drain()
	if h := readHost(t, j.bench); h.State != metal.HostChecked || h.ID == cancelled {
		t.Fatalf("the same server again: %+v", h)
	}
}

// A cancel never ends or opens what another call began while it read the clusters or waited for the host.
func TestHostCancelMeetsAnotherCall(t *testing.T) {
	j := newJoinBench(t)
	free := j.runner.Fleet
	kept := func(when string, err error, want metal.HostState, closed bool) {
		t.Helper()
		if !errors.Is(err, metal.ErrConflict) || j.engine.node == nil {
			t.Fatalf("%s: cancel answered %v, engine record %v", when, err, j.engine.node)
		}
		j.now(want, closed)
	}
	call := func(f func() (metal.Host, error)) chan error {
		done := make(chan error, 1)
		go func() { _, err := f(); done <- err }()
		return done
	}
	cancel := func() (metal.Host, error) { return j.svc.Cancel(j.ctx, j.m.ID) }
	// waiting lets want calls queue up behind the session that holds the host.
	waiting := func(ctx context.Context, want int) error {
		tx, err := j.db.Tx(ctx)
		if err != nil {
			return err
		}
		for range 1000 {
			var n int
			if err := j.db.Pool.QueryRow(j.ctx, `SELECT count(*) FROM pg_stat_activity a WHERE $1=ANY(pg_blocking_pids(a.pid))
OR EXISTS(SELECT 1 FROM unnest(pg_blocking_pids(a.pid)) b WHERE $1=ANY(pg_blocking_pids(b)))`, tx.Conn().PgConn().PID()).Scan(&n); err != nil || n >= want {
				return err
			}
			time.Sleep(5 * time.Millisecond)
		}
		return fmt.Errorf("%d calls do not wait for the host", want)
	}
	hold := func(during func(ctx context.Context) error) {
		t.Helper()
		if err := j.db.WithTx(j.ctx, func(ctx context.Context) error {
			tx, err := j.db.Tx(ctx)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `SELECT 1 FROM metal_hosts WHERE machine_id=$1 FOR UPDATE`, j.m.ID); err != nil {
				return err
			}
			return during(ctx)
		}); err != nil {
			t.Fatal(err)
		}
	}

	j.put(metal.HostStopped, false, "")
	j.exec(`UPDATE metal_hosts SET installed_at=NULL`)
	var retried, cancelled chan error
	hold(func(ctx context.Context) error {
		retried = call(func() (metal.Host, error) { return j.svc.Retry(j.ctx, j.m.ID, "operator") })
		if err := waiting(ctx, 1); err != nil {
			return err
		}
		cancelled = call(cancel)
		return waiting(ctx, 2)
	})
	if err := <-retried; err != nil {
		t.Fatalf("retry: %v", err)
	}
	kept("after a retry", <-cancelled, metal.HostChecking, false)
	if h := readHost(t, j.bench); h.Step != "host_enroll" {
		t.Fatalf("the new check was ended: %+v", h)
	}

	for name, tc := range map[string]struct {
		from, to metal.HostState
	}{
		"an approval":               {metal.HostChecked, metal.HostInstalling},
		"a job and no other change": {metal.HostStopped, metal.HostStopped},
	} {
		j.put(tc.from, false, "")
		hold(func(ctx context.Context) error {
			cancelled = call(cancel)
			if err := waiting(ctx, 1); err != nil {
				return err
			}
			tx, err := j.db.Tx(ctx)
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE metal_hosts SET state=$2 WHERE machine_id=$1`, j.m.ID, tc.to)
			}
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE metal_maintenance SET ended_at=NULL,progress=jsonb_set(progress,'{step}','"host_install_run"')
WHERE generation=(SELECT max(generation) FROM metal_maintenance WHERE machine_id=$1)`, j.m.ID)
			}
			return err
		})
		kept(name, <-cancelled, tc.to, false)
	}

	// The clusters were read before the join, so they do not show the node that joins now.
	for name, stop := range map[string]bool{"a join": false, "a join that failed": true} {
		j.put(metal.HostInstalled, false, "")
		j.runner.Fleet = fleetFunc(func() []metal.Member {
			_, err := j.svc.Join(j.ctx, j.m.ID)
			if err == nil && stop {
				_, err = j.svc.Stop(j.ctx, j.m.ID, "ssh failed")
			}
			if err != nil {
				t.Error(err)
			}
			return free.(testFleet)
		})
		_, err := cancel()
		want := metal.HostJoining
		if stop {
			want = metal.HostStopped
		}
		kept(name, err, want, true)
	}
	j.joined()
	if got := j.places(); !slices.Equal(got, []string{"member"}) {
		t.Fatalf("placement sees %v", got)
	}
}

type brokenFleet struct{}

func (brokenFleet) Read(context.Context) ([]metal.Member, error) {
	return nil, fmt.Errorf(`%w: Proxmox provider "other": could not read the cluster members`, metal.ErrUnread)
}
