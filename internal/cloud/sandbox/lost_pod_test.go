package sandbox

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A container that Kubernetes starts again has the image's first state: the sandbox must end with its container instead,
// also one started again from a record saved before the rule.
func TestSandboxContainerIsNeverStartedAgain(t *testing.T) {
	policy := func(cr map[string]any) string { return digStr(cr, "spec", "podTemplate", "spec", "restartPolicy") }
	cfg := Config{TemplateRegistry: "registry.example/t", Templates: map[string]Template{"py": {Image: "external.example/library/python:3.12", CPU: 1, MemoryGiB: 1}}}
	saved := BuildCR(cfg, "svc", Spec{ID: "sbx-00000009", ProjectID: "p1", Template: "py", CPU: 1, MemoryGiB: 1}, time.Unix(0, 0))
	if got := policy(saved); got != "Never" {
		t.Errorf("new sandbox: %q", got)
	}
	delete(dig(saved, "spec", "podTemplate", "spec").(map[string]any), "restartPolicy")
	f := newFake()
	if err := NewWithAPI(f, cfg, "svc").ResumeSandbox(context.Background(), "p1", saved, cfg.Templates["py"].Image, time.Now().Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	if got := policy(f.crs["sb-p1/sbx-00000009"]); got != "Never" {
		t.Errorf("saved sandbox: %q", got)
	}
}

// The words for a pod whose main container ended by itself, before and after the sandbox was ready.
func TestExitedContainerIsNamed(t *testing.T) {
	pod := map[string]any{"spec": map[string]any{"nodeName": "n1"}, "status": map[string]any{"phase": "Failed",
		"containerStatuses": []any{map[string]any{"name": "main", "state": map[string]any{"terminated": map[string]any{"exitCode": 137}}}}}}
	if got := failureReason(pod); got != endedProcess {
		t.Errorf("after the start: %q", got)
	}
	if p := startupProgress(pod); !p.Terminal || p.Reason != exitedBeforeReady {
		t.Errorf("during the start: %+v", p)
	}
	pod["status"].(map[string]any)["reason"] = "Evicted"
	if got := failureReason(pod); !strings.Contains(got, "evicted") {
		t.Errorf("evicted: %q", got)
	}
}

// The machine of a sandbox is lost: its pod is being removed for good, is gone, or is another one by now. The sandbox ends
// when it was last ready. The same pod, a pod that goes with its sandbox, and a pod nobody recorded prove nothing.
func TestSandboxEndsWithTheMachineThatHeldItsFiles(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
	stamp := func(minute int) string { return start.Add(time.Duration(minute) * time.Minute).Format(time.RFC3339) }
	pod := func(uid, created, deleted string) map[string]any {
		meta := map[string]any{"uid": uid, "creationTimestamp": created}
		if deleted != "" {
			meta["deletionTimestamp"] = deleted
		}
		return map[string]any{"metadata": meta}
	}
	for _, tc := range []struct {
		name    string
		now     int // minutes after the start; the timeout is 60
		ready   string
		readyAt int
		pod     map[string]any
		legacy  bool
		ended   string
	}{
		{name: "removed for good", now: 20, ready: "False", readyAt: 10, pod: pod("a", stamp(-1), stamp(15)), ended: stamp(10)},
		{name: "gone", now: 20, ready: "False", readyAt: 10, ended: stamp(10)},
		{name: "a new pod that starts", now: 20, ready: "False", readyAt: 10, pod: pod("b", stamp(16), ""), ended: stamp(10)},
		{name: "a new pod that is ready", now: 20, ready: "True", readyAt: 17, pod: pod("b", stamp(16), ""), ended: stamp(16)},
		{name: "the same pod, not ready", now: 20, ready: "False", readyAt: 10, pod: pod("a", stamp(-1), "")},
		{name: "the same pod, ready again", now: 20, ready: "True", readyAt: 17, pod: pod("a", stamp(-1), "")},
		{name: "its timeout", now: 60, ready: "False", readyAt: 60, pod: pod("a", stamp(-1), stamp(60))},
		{name: "started by an earlier version", now: 20, ready: "True", readyAt: 17, pod: pod("b", stamp(16), ""), legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			s := NewWithAPI(f, testConfig(), "svc")
			now := start
			s.now = func() time.Time { return now }
			sp := Spec{ProjectID: "p1", Template: "python", TimeoutSeconds: 3600}
			if _, err := s.CreateSandbox(ctx, &sp); err != nil {
				t.Fatal(err)
			}
			cr, key := f.crs["sb-p1/"+sp.ID], "pods/sb-p1/"+sp.ID
			f.core[key] = pod("a", stamp(-1), "")
			setReadyAt(cr, start)
			if d, err := s.GetSandbox(ctx, "p1", sp.ID); err != nil || d["status"] != StatusRunning {
				t.Fatal(d, err)
			}
			if tc.legacy {
				delete(dig(cr, "metadata", "annotations").(map[string]any), AnnotationPodUID)
			}
			now = start.Add(time.Duration(tc.now) * time.Minute)
			delete(f.core, key)
			if tc.pod != nil {
				f.core[key] = tc.pod
			}
			cr["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": tc.ready, "lastTransitionTime": stamp(tc.readyAt)}}}
			items, err := s.ListSandboxes(ctx, "p1")
			if err != nil {
				t.Fatal(err)
			}
			d := items[sp.ID]
			if tc.ended == "" {
				if d["status"] != StatusRunning || d["endReason"] != nil || digStr(cr, "spec", "operatingMode") != "" {
					t.Fatalf("ended: %v", d)
				}
				return
			}
			if d["status"] != StatusDeleted || d["endedAt"] != tc.ended || d["endReason"] != endedMachine {
				t.Fatalf("want the end at %s: %v", tc.ended, d)
			}
			if digStr(cr, "spec", "operatingMode") != "Suspended" {
				t.Error("the controller would go on with an empty pod")
			}
		})
	}
}
