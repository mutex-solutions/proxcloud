package kamaji

import (
	"context"
	"errors"
	"testing"
)

func TestWorkerIntentStopsAppAndReplacement(t *testing.T) {
	api := newFakeAPI()
	s := NewWithAPI(api, testCfg(), "k")
	api.apps[s.cfg.ArgoNamespace+"/c"] = map[string]any{"metadata": map[string]any{"name": "c", "uid": "u", "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelProject: "p", LabelService: "k"}}}
	hold := errors.New("worker pending")
	calls := 0
	s.WorkerChangeGuard = func(ctx context.Context, service, project, id, uid string) error {
		calls++
		if service != "k" || project != "p" || id != "c" || uid != "u" || ctx.Value(heldApp{}) != s.appLockName(id) {
			t.Fatal("unlocked or unrelated guard")
		}
		return hold
	}
	if err := s.PatchClusterApp(t.Context(), "c", func(map[string]any) error { t.Fatal("placement callback ran"); return nil }); err != hold {
		t.Fatal(err)
	}
	if err := s.ReplaceMachine(t.Context(), "c", "vm", true); err != hold {
		t.Fatal(err)
	}
	if calls != 2 || len(api.deleted) != 0 || len(api.listed) != 0 {
		t.Fatal("work ran before guard", calls, api.deleted, api.listed)
	}
}
