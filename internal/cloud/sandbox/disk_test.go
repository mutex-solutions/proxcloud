package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// Every sandbox pod carries a disk limit and a small request: CPU, GPU, a project's own template, native and envd, and
// a sandbox started again from a CR saved before the limit existed. The namespace quota does not name the disk: a pod
// without a request would then be refused.
func TestEverySandboxHasADiskLimit(t *testing.T) {
	check := func(name string, cr map[string]any) {
		t.Helper()
		res := dig(firstContainer(cr), "resources")
		m, _ := res.(map[string]any)
		if digStr(m, "limits", "ephemeral-storage") != "10Gi" || digStr(m, "requests", "ephemeral-storage") != "1Gi" {
			t.Errorf("%s: %v", name, res)
		}
		if dig(m, "limits", "cpu") != dig(m, "requests", "cpu") || dig(m, "limits", "memory") != dig(m, "requests", "memory") {
			t.Errorf("%s: requests and limits of CPU and memory differ: %v", name, res)
		}
	}
	cfg := testConfig()
	envd := cfg
	envd.Envd = true
	for name, s := range map[string]Spec{
		"cpu":    {ID: "sbx-1", ProjectID: "p1", Template: "python", CPU: 1, MemoryGiB: 2},
		"gpu":    {ID: "sbx-2", ProjectID: "p1", Template: "pytorch", CPU: 2, MemoryGiB: 8, GPU: &GPURequest{Model: "nvidia-3090", Count: 1}},
		"custom": {ID: "sbx-3", ProjectID: "p1", Template: "own", CPU: 1, MemoryGiB: 1, Custom: &Template{Image: "registry.example/t/p1/own:b1"}},
	} {
		check(name, BuildCR(cfg, "svc", s, time.Now()))
		check(name+" with envd", BuildCR(envd, "svc", s, time.Now()))
	}

	f := newFake()
	rcfg := Config{TemplateRegistry: "registry.example/t", Templates: map[string]Template{"py": {Image: "external.example/library/python:3.12", CPU: 1, MemoryGiB: 1}}}
	s := NewWithAPI(f, rcfg, "svc")
	saved := BuildCR(rcfg, "svc", Spec{ID: "sbx-00000009", ProjectID: "p1", Template: "py", CPU: 1, MemoryGiB: 1}, time.Unix(0, 0))
	for _, kind := range []string{"requests", "limits"} {
		delete(dig(firstContainer(saved), "resources", kind).(map[string]any), "ephemeral-storage")
	}
	if err := s.ResumeSandbox(context.Background(), "p1", saved, rcfg.Templates["py"].Image, time.Now().Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	check("resumed", f.crs["sb-p1/sbx-00000009"])
	for ns, q := range f.quotas {
		for k := range dig(q, "spec", "hard").(map[string]any) {
			if strings.Contains(k, "ephemeral") {
				t.Errorf("quota of %s names %s", ns, k)
			}
		}
	}
}

// A running sandbox whose pod was evicted ends: DELETED at the eviction with a reason, not RUNNING (and billed) until
// its timeout. It stays readable for endedKeep, takes no command and no new end, and its row keeps the end.
func TestEvictedSandboxEndsWithAReason(t *testing.T) {
	const overLimit, lowNode = `Container main exceeded its local ephemeral storage limit "10Gi". `,
		"The node was low on resource: ephemeral-storage. Threshold quantity: 4Gi, available: 3Gi. Container main was using 2Gi, request is 1Gi, has larger consumption of ephemeral-storage. "
	for _, tc := range []struct{ name, message, want string }{
		{"over its own limit", overLimit, "more than the 10 GiB of disk"},
		{"over the pod's limit", "Pod ephemeral local storage usage exceeds the total limit of containers 10Gi. ", "more than the 10 GiB of disk"},
		{"a machine short of disk", lowNode, "failed or was evicted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFake()
			s := NewWithAPI(f, testConfig(), "svc")
			now := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
			s.now = func() time.Time { return now }
			sp := Spec{ProjectID: "p1", Template: "python", TimeoutSeconds: 3600}
			if _, err := s.CreateSandbox(ctx, &sp); err != nil {
				t.Fatal(err)
			}
			cr := f.crs["sb-p1/"+sp.ID]
			cond := func(typ, status string) map[string]any {
				return map[string]any{"type": typ, "status": status, "lastTransitionTime": now.Format(time.RFC3339)}
			}
			cr["status"] = map[string]any{"conditions": []any{cond("Ready", "True")}}
			if d, err := s.GetSandbox(ctx, "p1", sp.ID); err != nil || d["status"] != StatusRunning {
				t.Fatal(d, err)
			}

			now = now.Add(5 * time.Minute)
			evicted := now.Format(time.RFC3339)
			cr["status"] = map[string]any{"conditions": []any{cond("Ready", "False"), cond("Finished", "True")}}
			f.core["pods/sb-p1/"+sp.ID] = map[string]any{"status": map[string]any{"phase": "Failed", "reason": "Evicted", "message": tc.message}}
			now = now.Add(time.Minute)
			items, err := s.ListSandboxes(ctx, "p1")
			if err != nil {
				t.Fatal(err)
			}
			d := items[sp.ID]
			if reason := str(d["endReason"]); d["status"] != StatusDeleted || d["ready"] != false || d["endedAt"] != evicted || d["shutdownTime"] != evicted ||
				!strings.Contains(reason, tc.want) || strings.Contains(reason, "Container") || strings.Contains(reason, "node") {
				t.Fatalf("evicted: %v", d)
			}
			removal := now.Add(endedKeep).Format(time.RFC3339)
			if got := digStr(cr, "spec", "shutdownTime"); got != removal {
				t.Errorf("removed at %s, want %s", got, removal)
			}
			if digStr(cr, "spec", "operatingMode") != "Suspended" {
				t.Error("the controller would start a new pod")
			}
			// A later read, its pod gone, says the same and does not move the removal, whatever the controller says.
			now = now.Add(time.Minute)
			delete(f.core, "pods/sb-p1/"+sp.ID)
			cr["status"] = map[string]any{"conditions": []any{cond("Ready", "True"), cond("Finished", "False")}}
			if again, err := s.GetSandbox(ctx, "p1", sp.ID); err != nil || again["endReason"] != d["endReason"] || again["startup"] != nil || digStr(cr, "spec", "shutdownTime") != removal {
				t.Errorf("read again: %v %v", again, err)
			}
			var ended *EndedError
			if _, err := s.SetTimeout(ctx, "p1", sp.ID, 600); !errors.As(err, &ended) || !errors.Is(err, ErrNotFound) || digStr(cr, "spec", "shutdownTime") != removal {
				t.Errorf("a new end: %v", err)
			}
			if _, err := s.Exec(ctx, "p1", sp.ID, []string{"true"}, nil, 0); !errors.As(err, &ended) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("exec: %v", err)
			}
			row := cloud.CloudResource{Type: cloud.TypeSandbox, Data: d}
			MarkVanished(&row, now.Add(time.Hour))
			if row.Data["endedAt"] != evicted || row.Data["endReason"] != d["endReason"] {
				t.Errorf("row once it is gone: %v", row.Data)
			}
		})
	}
}

// A sandbox that is not Ready for another reason (a restart, a failing probe) has not ended.
func TestNotReadyIsNotEnded(t *testing.T) {
	for name, conds := range map[string][]any{
		"restarting":   {map[string]any{"type": "Ready", "status": "False"}},
		"not finished": {map[string]any{"type": "Finished", "status": "False", "lastTransitionTime": "2026-12-31T08:00:00Z"}},
	} {
		cr := map[string]any{"metadata": map[string]any{"annotations": map[string]any{AnnotationRunningSince: "2026-12-31T07:00:00Z"}}, "status": map[string]any{"conditions": conds}}
		if d := sandboxData(cr); d["status"] != StatusRunning || d["endReason"] != nil || Ended(d) != nil {
			t.Errorf("%s: %v", name, d)
		}
	}
}

// A start that fails on the disk limit says so.
func TestStartOverTheDiskLimitSaysSo(t *testing.T) {
	p := startupProgress(map[string]any{"status": map[string]any{"phase": "Failed", "reason": "Evicted", "message": `Container main exceeded its local ephemeral storage limit "10Gi". `}})
	if !p.Terminal || !strings.Contains(p.Reason, "10 GiB of disk") {
		t.Error(p)
	}
}

// evictedFixture is a service with one sandbox that ran from 11:30:00 and evict, which ends its pod at 12:00:59; the
// controller sees that at 12:01:01.
func evictedFixture(t *testing.T) (f *readyCASAPI, s *Service, id string, evict func()) {
	t.Helper()
	f = &readyCASAPI{fakeAPI: newFake()}
	s = NewWithAPI(f, testConfig(), "svc")
	now := time.Date(2026, 12, 31, 11, 30, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	sp := Spec{ProjectID: "p1", Template: "python", TimeoutSeconds: 7200}
	if _, err := s.CreateSandbox(context.Background(), &sp); err != nil {
		t.Fatal(err)
	}
	cr := f.crs["sb-p1/"+sp.ID]
	setReadyAt(cr, now)
	if d, err := s.GetSandbox(context.Background(), "p1", sp.ID); err != nil || d["status"] != StatusRunning {
		t.Fatal(d, err)
	}
	return f, s, sp.ID, func() {
		now = time.Date(2026, 12, 31, 12, 1, 1, 0, time.UTC)
		cr["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False"},
			map[string]any{"type": "Finished", "status": "True", "lastTransitionTime": now.Format(time.RFC3339)}}}
		meta := cr["metadata"].(map[string]any)
		meta["resourceVersion"] = str(meta["resourceVersion"]) + "1"
		f.core["pods/sb-p1/"+sp.ID] = map[string]any{"status": map[string]any{"phase": "Failed", "reason": "Evicted",
			"message":           `Container main exceeded its local ephemeral storage limit "10Gi". `,
			"containerStatuses": []any{map[string]any{"name": "main", "state": map[string]any{"terminated": map[string]any{"finishedAt": "2026-12-31T12:00:59Z"}}}}}}
	}
}

// The first call after an eviction gives the reason, whichever it is, and records the end.
func TestFirstCallAfterAnEvictionSaysWhy(t *testing.T) {
	ctx := context.Background()
	for name, call := range map[string]func(s *Service, id string) error{
		"exec": func(s *Service, id string) error {
			_, err := s.Exec(ctx, "p1", id, []string{"true"}, nil, 0)
			return err
		},
		"timeout":  func(s *Service, id string) error { _, err := s.SetTimeout(ctx, "p1", id, 600); return err },
		"snapshot": func(s *Service, id string) error { return s.SnapshotFS(ctx, "p1", id, io.Discard) },
		"save":     func(s *Service, id string) error { _, err := s.SavedSandbox(ctx, "p1", id); return err },
		"network":  func(s *Service, id string) error { return s.SetNetwork(ctx, "p1", id, nil) },
		"access":   func(s *Service, id string) error { _, err := s.AccessFor(ctx, "p1", id); return err },
		"logs":     func(s *Service, id string) error { _, err := s.Logs(ctx, "p1", id, 10); return err },
	} {
		f, s, id, evict := evictedFixture(t)
		evict()
		var ended *EndedError
		if err := call(s, id); !errors.As(err, &ended) || !strings.Contains(err.Error(), "10 GiB of disk") {
			t.Errorf("%s: %v", name, err)
		}
		if cr := f.crs["sb-p1/"+id]; digStr(cr, "metadata", "annotations", AnnotationEndedAt) == "" || digStr(cr, "spec", "operatingMode") != "Suspended" {
			t.Errorf("%s: the end is not recorded", name)
		}
	}
}

// The end is when the container stopped, not when the controller saw it: a minute more would be billed. A time that
// cannot be (none, before the start, after the controller saw it) is not taken.
func TestEndIsWhenTheContainerStopped(t *testing.T) {
	for finished, want := range map[string]string{
		"2026-12-31T12:00:59Z": "2026-12-31T12:00:59Z",
		"":                     "2026-12-31T12:01:01Z",
		"1970-01-01T00:00:00Z": "2026-12-31T12:01:01Z",
		"2026-12-31T12:09:00Z": "2026-12-31T12:01:01Z",
	} {
		f, s, id, evict := evictedFixture(t)
		evict()
		cs := dig(f.core["pods/sb-p1/"+id], "status", "containerStatuses").([]any)
		dig(cs[0].(map[string]any), "state", "terminated").(map[string]any)["finishedAt"] = finished
		for range 2 { // the second read has no pod any more
			if d, err := s.GetSandbox(context.Background(), "p1", id); err != nil || d["endedAt"] != want {
				t.Errorf("finished at %q: ended at %v, want %s (%v)", finished, d["endedAt"], want, err)
			}
			delete(f.core, "pods/sb-p1/"+id)
		}
	}
}

// Two replicas: one read the sandbox, then it was evicted and the other recorded the end. The first must neither give
// it a new end nor replace the reason.
func TestStaleReadDoesNotUndoTheEnd(t *testing.T) {
	ctx := context.Background()
	for name, call := range map[string]func(s *Service, id string) error{
		"timeout": func(s *Service, id string) error {
			if _, err := s.SetTimeout(ctx, "p1", id, 7200); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("new timeout: %w", err)
			}
			return nil
		},
		"pause hold": func(s *Service, id string) error { return s.ShutdownAt(ctx, "p1", id, s.now().Add(20*time.Hour)) },
	} {
		f, s, id, evict := evictedFixture(t)
		f.afterRead = func() {
			f.afterRead = nil
			evict()
			if _, err := s.GetSandbox(ctx, "p1", id); err != nil {
				t.Fatal(err)
			}
		}
		if err := call(s, id); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got, want := digStr(f.crs["sb-p1/"+id], "spec", "shutdownTime"), s.now().Add(endedKeep).Format(time.RFC3339); got != want {
			t.Errorf("%s: removed at %s, want %s", name, got, want)
		}
	}

	f, s, id, evict := evictedFixture(t)
	evict()
	f.afterRead = func() {
		f.afterRead = nil
		if _, err := s.GetSandbox(ctx, "p1", id); err != nil {
			t.Fatal(err)
		}
		delete(f.core, "pods/sb-p1/"+id)
	}
	if d, err := s.GetSandbox(ctx, "p1", id); err != nil || !strings.Contains(str(d["endReason"]), "10 GiB of disk") || d["endedAt"] != "2026-12-31T12:00:59Z" {
		t.Errorf("the second record replaced the first: %v %v", d, err)
	}
}
