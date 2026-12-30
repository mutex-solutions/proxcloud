package kamaji

import (
	"slices"
	"testing"
)

func TestPruneRequiresUnambiguousPins(t *testing.T) {
	if nodes, ok := chartImageNodes("pve1=9201,pve2=9202"); !ok || !slices.Equal(nodes, []string{"pve1", "pve2"}) {
		t.Fatalf("valid pins: %v %t", nodes, ok)
	}
	md := map[string]any{"metadata": map[string]any{"name": "pc-c-a-removed-pve3", "labels": map[string]any{
		labelClusterName: "pc-c-a", labelNodeGroup: "removed"}}}
	values := func(pins string) map[string]any {
		return map[string]any{"nodeGroups": []any{map[string]any{"name": "workers", "machineCount": 1, "machineImageId": pins}}}
	}
	if len(dueMachineDeployments("pc-c-a", values("pve1=9201"), []map[string]any{md}, false)) != 1 {
		t.Fatal("control: the removed group should be due")
	}
	for _, pin := range []string{"", "pve2", "=9202", "pve2=", "pve2=92=02", " pve2=9202", "pve2=9202\t", "pve2=\u00a09202"} {
		pins := "pve1=9201," + pin
		if nodes, ok := chartImageNodes(pins); ok || len(nodes) != 0 {
			t.Errorf("accepted partial pin list %q", pins)
		}
		if gone := dueMachineDeployments("pc-c-a", values(pins), []map[string]any{md}, false); len(gone) != 0 {
			t.Errorf("%q: would remove %v", pins, gone)
		}
	}
}
