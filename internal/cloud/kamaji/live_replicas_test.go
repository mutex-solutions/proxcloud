package kamaji

import (
	"context"
	"testing"
)

// LiveReplicas reads every MachineDeployment of the cluster, including a kept old object on a node its group's values
// no longer name: the placement of a fixed group uses it when that node returns into the image before a move ends.
func TestLiveReplicasIncludesKeptMachineDeployments(t *testing.T) {
	api := newFakeAPI()
	api.mds = []map[string]any{{
		"metadata": map[string]any{"name": "pc-c-1-workers-pve1", "labels": map[string]any{
			labelClusterName: "pc-c-1", labelNodeGroup: "workers"}},
		"spec":   map[string]any{"replicas": float64(2)},
		"status": map[string]any{"readyReplicas": float64(2)},
	}}
	now, _, unready, err := NewWithAPI(api, testCfg(), "svc-1").LiveReplicas(context.Background(), "p1", "pc-c-1")
	if err != nil {
		t.Fatal(err)
	}
	if now["workers"]["pve1"] != 2 || unready["workers"]["pve1"] != 0 {
		t.Fatalf("live replicas = %v, unready %v; want the kept object's 2 on pve1", now, unready)
	}
}
