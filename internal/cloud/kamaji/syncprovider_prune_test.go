package kamaji

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// The row written by the pass that deletes an obsolete MachineDeployment must not keep counting its workers until the
// next pass: the pass just proved the group has its replacements ready, so the deleted object is gone from this row too.
func TestSyncProviderRowDropsAMachineDeploymentPrunedInTheSamePass(t *testing.T) {
	const id, project = "pc-c-1", "p1"
	app := map[string]any{
		"metadata": map[string]any{"name": id, "namespace": "argocd", "labels": map[string]any{
			LabelManagedBy: ManagedByValue, LabelService: "svc-1", LabelProject: project}},
		"spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": map[string]any{
			"nodeGroups": []any{map[string]any{"name": "workers", "machineFlavor": "f", "machineImageId": "pve2=9302", "machineCount": 1}}}}}},
	}
	md := func(node string, replicas, ready float64) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": id + "-workers-" + node, "labels": map[string]any{labelClusterName: id, labelNodeGroup: "workers"}},
			"spec":     map[string]any{"replicas": replicas},
			"status":   map[string]any{"replicas": replicas, "readyReplicas": ready, "phase": "Running"},
		}
	}
	api := newFakeAPI()
	api.apps["argocd/"+id] = app
	// The fake keeps a deleted object listed, as the API server can while it terminates: the row must still drop it.
	api.mds = []map[string]any{md("pve1", 1, 1), md("pve2", 1, 1)}

	rows, err := NewWithAPI(api, testCfg(), "svc-1").SyncProvider("r1", project).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"machinedeployments:" + NamespaceFor(project) + "/" + id + "-workers-pve1"}; !slices.Equal(api.deleted, want) {
		t.Fatalf("deleted %v, want %v", api.deleted, want)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	groups := rows[0].Data["cluster"].(map[string]any)["node_groups"].([]any)
	g := groups[0].(map[string]any)
	if g["replicas"] != float64(1) || g["ready_replicas"] != float64(1) {
		t.Fatalf("node group after the delete = %v, want the remaining object's 1 replica and 1 ready", g)
	}
}

// A delete that fails leaves the object in the row as it still exists: only what the pass actually deleted is dropped.
func TestSyncProviderRowKeepsAMachineDeploymentWhoseDeleteFailed(t *testing.T) {
	const id, project = "pc-c-1", "p1"
	app := map[string]any{
		"metadata": map[string]any{"name": id, "namespace": "argocd", "labels": map[string]any{
			LabelManagedBy: ManagedByValue, LabelService: "svc-1", LabelProject: project}},
		"spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": map[string]any{
			"nodeGroups": []any{map[string]any{"name": "workers", "machineFlavor": "f", "machineImageId": "pve2=9302", "machineCount": 1}}}}}},
	}
	md := func(node string) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": id + "-workers-" + node, "labels": map[string]any{labelClusterName: id, labelNodeGroup: "workers"}},
			"spec":     map[string]any{"replicas": 1.0},
			"status":   map[string]any{"replicas": 1.0, "readyReplicas": 1.0, "phase": "Running"},
		}
	}
	api := newFakeAPI()
	api.apps["argocd/"+id] = app
	api.mds = []map[string]any{md("pve1"), md("pve2")}
	api.deleteErr = map[string]error{id + "-workers-pve1": errors.New("403 forbidden")}

	rows, err := NewWithAPI(api, testCfg(), "svc-1").SyncProvider("r1", project).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	g := rows[0].Data["cluster"].(map[string]any)["node_groups"].([]any)[0].(map[string]any)
	if g["replicas"] != float64(2) || g["ready_replicas"] != float64(2) {
		t.Fatalf("node group after a failed delete = %v, want both objects' 2 replicas", g)
	}
}

// A disabled project's cleanup provider lists only rows that already exist and skips the autoscale write a suspension
// would otherwise leave open.
func TestCleanupProviderListsOnlyExistingRowsAndMakesNoValueWrites(t *testing.T) {
	ctx := context.Background()
	api, svc := asService(asApp(map[string]any{"enabled": true, "paused": true}, time.Now().Add(-time.Hour),
		asGroup("pve1=1", 1, 3, map[string]int{"pve1": 1}, map[string]int{"pve1": 3})), asMD("pve1", 2, 2))
	svc.ProjectEnabled = func(context.Context, string) (bool, error) { return true, nil }
	pausedSeen.Delete(svc.pausedKey(asID))
	if rows, err := svc.CleanupProvider("r1", asProject, map[string]bool{}).List(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("cleanup for no existing rows = %d rows, %v; want 0", len(rows), err)
	}
	if api.writes != 0 || dig(api.values(), "autoscaler", "paused") != true {
		t.Fatalf("cleanup for no existing rows wrote values: writes=%d paused=%v", api.writes, dig(api.values(), "autoscaler", "paused"))
	}
	if rows, err := svc.CleanupProvider("r1", asProject, map[string]bool{asID: true}).List(ctx); err != nil || len(rows) != 1 {
		t.Fatalf("cleanup for an existing row = %d rows, %v; want 1", len(rows), err)
	}
	if api.writes != 0 || dig(api.values(), "autoscaler", "paused") != true {
		t.Fatalf("cleanup wrote values for a disabled project: writes=%d paused=%v", api.writes, dig(api.values(), "autoscaler", "paused"))
	}
}
