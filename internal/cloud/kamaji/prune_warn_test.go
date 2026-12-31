package kamaji

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

type pruneWarnRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type pruneWarnCapture struct {
	mu      sync.Mutex
	records *[]pruneWarnRecord
	attrs   []slog.Attr
}

func (h *pruneWarnCapture) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (h *pruneWarnCapture) Handle(_ context.Context, r slog.Record) error {
	e := pruneWarnRecord{level: r.Level, msg: r.Message, attrs: map[string]any{}}
	for _, a := range h.attrs {
		e.attrs[a.Key] = a.Value.Any()
	}
	r.Attrs(func(a slog.Attr) bool {
		e.attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	*h.records = append(*h.records, e)
	h.mu.Unlock()
	return nil
}
func (h *pruneWarnCapture) WithAttrs(as []slog.Attr) slog.Handler {
	n := *h
	n.attrs = append(append([]slog.Attr{}, h.attrs...), as...)
	return &n
}
func (h *pruneWarnCapture) WithGroup(string) slog.Handler { return h }

func capturePruneLogs(t *testing.T) *[]pruneWarnRecord {
	t.Helper()
	old := slog.Default()
	records := &[]pruneWarnRecord{}
	slog.SetDefault(slog.New(&pruneWarnCapture{records: records}))
	t.Cleanup(func() { slog.SetDefault(old) })
	return records
}

func clearPruneForbiddenWarns() {
	pruneForbiddenWarns.Lock()
	pruneForbiddenWarns.entries = map[string]pruneForbiddenWarnEntry{}
	pruneForbiddenWarns.Unlock()
}

func resetPruneWarnState(t *testing.T) {
	t.Helper()
	clearPruneForbiddenWarns()
	t.Cleanup(clearPruneForbiddenWarns)
}

type countingDeleteAPI struct {
	*fakeAPI
	attempts int
}

func (a *countingDeleteAPI) DeleteCR(ctx context.Context, group, version, plural, ns, name string) error {
	a.attempts++
	return a.fakeAPI.DeleteCR(ctx, group, version, plural, ns, name)
}

// pruneWarnSite is one cluster with a kept group whose old MachineDeployment pve1 is due for deletion, with its
// DeleteCR failing with errs by node name.
func pruneWarnSite(t *testing.T, serviceID, clusterID string, errs map[string]error) (*countingDeleteAPI, *fakeAPI) {
	t.Helper()
	app := map[string]any{
		"metadata": map[string]any{"name": clusterID, "namespace": "argocd", "labels": map[string]any{
			LabelManagedBy: ManagedByValue, LabelService: serviceID, LabelProject: "p1"}},
		"spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": map[string]any{
			"nodeGroups": []any{map[string]any{"name": "workers", "machineFlavor": "f", "machineImageId": "pve2=9302", "machineCount": 1}}}}}},
	}
	md := func(node string) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": clusterID + "-workers-" + node, "labels": map[string]any{labelClusterName: clusterID, labelNodeGroup: "workers"}},
			"spec":     map[string]any{"replicas": 1.0},
			"status":   map[string]any{"replicas": 1.0, "readyReplicas": 1.0, "phase": "Running"},
		}
	}
	api := newFakeAPI()
	api.apps["argocd/"+clusterID] = app
	api.mds = []map[string]any{md("pve1"), md("pve2")}
	api.deleteErr = map[string]error{}
	for node, err := range errs {
		api.deleteErr[clusterID+"-workers-"+node] = err
	}
	return &countingDeleteAPI{fakeAPI: api}, api
}

func pruneWarnMessages(records *[]pruneWarnRecord) []pruneWarnRecord {
	out := []pruneWarnRecord{}
	for _, r := range *records {
		if r.level == slog.LevelWarn && strings.Contains(r.msg, "a MachineDeployment of a node group that has its workers on other nodes now was not deleted") {
			out = append(out, r)
		}
	}
	return out
}

var errKubeForbidden = &kamajik8s.APIError{Status: 403, Message: `machinedeployments.cluster.x-k8s.io is forbidden`}

// The later pass is retried on every read, but a repeated 403 warning is emitted once per service/cluster at a time.
func TestPruneForbiddenWarningThrottledPerServiceCluster(t *testing.T) {
	resetPruneWarnState(t)
	records := capturePruneLogs(t)
	ctx := context.Background()

	api, _ := pruneWarnSite(t, "svc-1", "pc-c-1", map[string]error{"pve1": errKubeForbidden})
	svc := NewWithAPI(api, testCfg(), "svc-1")
	for range 3 {
		if _, err := svc.SyncProvider("r1", "p1").List(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if api.attempts != 3 {
		t.Fatalf("delete attempts = %d, want 3: retries must not be blocked", api.attempts)
	}
	warns := pruneWarnMessages(records)
	if len(warns) != 1 || warns[0].attrs["cluster"] != "pc-c-1" || warns[0].attrs["suppressed"] != nil {
		t.Fatalf("warnings after 3 reads = %+v, want one first warning without suppressed", warns)
	}
	// Another cluster of the same service and another service's cluster warn at once.
	api2, _ := pruneWarnSite(t, "svc-1", "pc-c-2", map[string]error{"pve1": errKubeForbidden})
	if _, err := NewWithAPI(api2, testCfg(), "svc-1").SyncProvider("r1", "p1").List(ctx); err != nil {
		t.Fatal(err)
	}
	api3, _ := pruneWarnSite(t, "svc-2", "pc-c-1", map[string]error{"pve1": errKubeForbidden})
	if _, err := NewWithAPI(api3, testCfg(), "svc-2").SyncProvider("r1", "p1").List(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(pruneWarnMessages(records)); got != 3 {
		t.Fatalf("warnings for svc-1/pc-c-1, svc-1/pc-c-2 and svc-2/pc-c-1 = %d, want 3", got)
	}
	// A fourth read of the first cluster is still inside the interval: suppressed.
	if _, err := svc.SyncProvider("r1", "p1").List(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(pruneWarnMessages(records)); got != 3 {
		t.Fatalf("warnings inside interval = %d, want still 3", got)
	}
}

// The warning table emits the first 403, suppresses inside the interval, emits again after it with the suppressed
// count, treats a backwards clock as due, and bounds its memory by evicting the oldest key.
func TestPruneForbiddenWarnLimiterIntervalBackwardsAndBounds(t *testing.T) {
	l := &pruneForbiddenWarnTable{}
	t0 := time.Unix(1_800_000_000, 0)
	if emit, suppressed := l.due("svc/c1", t0); !emit || suppressed != 0 {
		t.Fatalf("first warning = %v/%d, want emit/0", emit, suppressed)
	}
	if emit, _ := l.due("svc/c1", t0.Add(pruneForbiddenWarnEvery-time.Second)); emit {
		t.Fatal("warning inside interval was not suppressed")
	}
	if emit, _ := l.due("svc/c1", t0.Add(pruneForbiddenWarnEvery)); !emit {
		t.Fatal("warning at interval end was suppressed")
	}
	if emit, _ := l.due("svc/c1", t0.Add(pruneForbiddenWarnEvery+time.Minute)); emit {
		t.Fatal("warning after interval was not suppressed")
	}
	// The clock went backwards: warn at once instead of suppressing until it catches up.
	if emit, suppressed := l.due("svc/c1", t0.Add(time.Hour)); !emit || suppressed != 1 {
		t.Fatalf("backwards clock = %v/%d, want emit/1", emit, suppressed)
	}
	if emit, _ := l.due("svc/c1", t0.Add(time.Hour+time.Minute)); emit {
		t.Fatal("warning inside interval after a backwards clock was not suppressed")
	}
	// After the interval it warns again and reports what was suppressed.
	if emit, suppressed := l.due("svc/c1", t0.Add(2*time.Hour)); !emit || suppressed != 1 {
		t.Fatalf("after interval = %v/%d, want emit/1", emit, suppressed)
	}

	// Bounded table: one key per second, so the oldest evicted is deterministic.
	l = &pruneForbiddenWarnTable{}
	start := time.Unix(1_800_100_000, 0)
	for i := range pruneForbiddenWarnMax + 50 {
		at := start.Add(time.Duration(i) * time.Second)
		if emit, _ := l.due(fmt.Sprintf("svc/key-%04d", i), at); !emit {
			t.Fatalf("first warning for key %d suppressed", i)
		}
	}
	l.Lock()
	size := len(l.entries)
	l.Unlock()
	if size != pruneForbiddenWarnMax {
		t.Fatalf("limiter entries = %d, want cap %d", size, pruneForbiddenWarnMax)
	}
	end := start.Add(time.Duration(pruneForbiddenWarnMax+50) * time.Second)
	// Oldest key was evicted, so it warns again instead of staying suppressed forever.
	if emit, _ := l.due("svc/key-0000", end); !emit {
		t.Fatal("an evicted key stayed suppressed forever")
	}
	// A recent key is still present and suppressed inside the interval, then re-emits after it.
	recent := fmt.Sprintf("svc/key-%04d", pruneForbiddenWarnMax+49)
	if emit, _ := l.due(recent, end); emit {
		t.Fatal("a recent key warned again inside the interval")
	}
	if emit, suppressed := l.due(recent, end.Add(pruneForbiddenWarnEvery)); !emit || suppressed != 1 {
		t.Fatalf("after the interval: emit=%v suppressed=%d, want true/1", emit, suppressed)
	}
	// clear resets one key so its next warning is immediate.
	l.clear(recent)
	if emit, suppressed := l.due(recent, end.Add(pruneForbiddenWarnEvery+time.Second)); !emit || suppressed != 0 {
		t.Fatalf("after clear: emit=%v suppressed=%d, want true/0", emit, suppressed)
	}
}

// Other failures and mixed errors are never throttled: each pass logs the full error.
func TestPruneOtherErrorsWarnOnEveryPass(t *testing.T) {
	resetPruneWarnState(t)
	records := capturePruneLogs(t)
	ctx := context.Background()
	notFound := &kamajik8s.APIError{Status: 404, Message: "not found"}
	api, _ := pruneWarnSite(t, "svc-1", "pc-c-1", map[string]error{"pve1": notFound})
	svc := NewWithAPI(api, testCfg(), "svc-1")
	for range 2 {
		if _, err := svc.SyncProvider("r1", "p1").List(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if api.attempts != 2 {
		t.Fatalf("delete attempts = %d, want 2", api.attempts)
	}
	if got := pruneWarnMessages(records); len(got) != 2 {
		t.Fatalf("warnings for a repeated non-403 error = %d, want 2", len(got))
	}

	// One 403 and one other failure in the same pass: the joined error is logged every time, not throttled as a 403.
	clearPruneForbiddenWarns()
	records = &[]pruneWarnRecord{}
	slog.SetDefault(slog.New(&pruneWarnCapture{records: records}))
	api, base := pruneWarnSite(t, "svc-1", "pc-c-2", map[string]error{"pve1": errKubeForbidden, "pve3": notFound})
	base.mds = append(base.mds, map[string]any{
		"metadata": map[string]any{"name": "pc-c-2-workers-pve3", "labels": map[string]any{labelClusterName: "pc-c-2", labelNodeGroup: "workers"}},
		"spec":     map[string]any{"replicas": 1.0}, "status": map[string]any{"replicas": 1.0, "readyReplicas": 1.0, "phase": "Running"},
	})
	svc = NewWithAPI(api, testCfg(), "svc-1")
	for range 2 {
		if _, err := svc.SyncProvider("r1", "p1").List(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if api.attempts != 4 {
		t.Fatalf("delete attempts for two due objects over two reads = %d, want 4", api.attempts)
	}
	warns := pruneWarnMessages(records)
	if len(warns) != 2 || !strings.Contains(fmt.Sprint(warns[0].attrs["err"]), "404") || !strings.Contains(fmt.Sprint(warns[0].attrs["err"]), "403") {
		t.Fatalf("warnings for mixed errors = %+v, want two full joined warnings", warns)
	}
}

// A busy lock or a pass that deleted nothing leaves the 403 history intact; a real successful delete clears it.
func TestPruneForbiddenWarningLockBusyAndSuccessReset(t *testing.T) {
	resetPruneWarnState(t)
	records := capturePruneLogs(t)
	ctx := context.Background()

	api, base := pruneWarnSite(t, "svc-1", "pc-c-1", map[string]error{"pve1": errKubeForbidden})
	svc := NewWithAPI(api, testCfg(), "svc-1")
	if _, err := svc.SyncProvider("r1", "p1").List(ctx); err != nil {
		t.Fatal(err)
	}
	if got := pruneWarnMessages(records); len(got) != 1 {
		t.Fatalf("first 403 warnings = %d, want 1", len(got))
	}
	// The cluster's lock is busy: the later pass returns nothing and deletes nothing. It must not clear the throttle.
	svc.AppLock = func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
		return ctx, func() {}, false, nil
	}
	attempts := api.attempts
	if _, err := svc.SyncProvider("r1", "p1").List(ctx); err != nil {
		t.Fatal(err)
	}
	if api.attempts != attempts {
		t.Fatalf("busy lock attempted a delete")
	}
	svc.AppLock = nil
	if _, err := svc.SyncProvider("r1", "p1").List(ctx); err != nil {
		t.Fatal(err)
	}
	if got := pruneWarnMessages(records); len(got) != 1 {
		t.Fatalf("warnings after a busy-lock no-op = %d, want still 1: history was cleared without a delete", len(got))
	}
	// A successful delete clears the entry, so a later 403 warns immediately.
	base.deleteErr = map[string]error{}
	if _, err := svc.SyncProvider("r1", "p1").List(ctx); err != nil {
		t.Fatal(err)
	}
	base.deleteErr = map[string]error{"pc-c-1-workers-pve1": errKubeForbidden}
	if _, err := svc.SyncProvider("r1", "p1").List(ctx); err != nil {
		t.Fatal(err)
	}
	if got := pruneWarnMessages(records); len(got) != 2 {
		t.Fatalf("warnings after a successful delete and a new 403 = %d, want 2", len(got))
	}
}
