package project

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestNodeGroupBaseline(t *testing.T) {
	makeValues := func() map[string]any {
		return map[string]any{"nodeGroups": kamaji.NodeGroupValues(kamaji.ClusterDefaults{}, "1.35.10", []kamaji.NodeGroup{
			{Name: "fixed", FlavorID: "small", Count: 2, RootVolumeGiB: 40, ImageID: "one=100", ImageVariant: "nvidia",
				Labels: map[string]string{"tier": "dev", "zone": "one"}, Taints: []string{"a:NoSchedule", "b=c:NoExecute"},
				GPUs: &kamaji.MachineGPUs{Model: "tesla", Count: 1}},
			{Name: "batch", FlavorID: "medium", RootVolumeGiB: 50, Autoscale: true, Min: 1, Max: 5},
		})}
	}
	input := func() []any {
		// Decode the way an API client gets these numbers, not Go ints.
		wire, err := json.Marshal(kamaji.NodeGroupsFromValues(makeValues()))
		if err != nil {
			t.Fatal(err)
		}
		var out []any
		if err := json.Unmarshal(wire, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	parse := func(groups []any) (nodeGroupBaseline, error) {
		return expectedNodeGroups(map[string]any{"expected": map[string]any{"nodeGroups": groups}})
	}
	rows := input()
	first := rows[0].(map[string]any)
	first["taints"] = []any{"b=c:NoExecute", "a=:NoSchedule"}
	first["image_id"], first["replicas"], first["gpu_count"] = "one=200", 7, 2
	second := rows[1].(map[string]any)
	second["placement"], second["most"], second["labels"] = map[string]any{"two": 3}, 8, map[string]any{}
	second["progress"] = map[string]any{"code": "starting"}
	rows[0], rows[1] = rows[1], rows[0]
	was, err := parse(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := was.unchanged(makeValues()); err != nil {
		t.Fatalf("observations and group order are not changes: %v", err)
	}
	for _, tc := range []struct {
		group int
		field string
		value any
	}{
		{0, "name", "other"}, {0, "machineFlavor", "medium"}, {0, "machineCount", 3},
		{0, "machineRootVolume", map[string]any{"diskSize": 80}}, {0, "imageVariant", "other"},
		{0, "nodeLabels", map[string]any{"tier": "dev"}}, {0, "taints", nil},
		{1, "machineCountMax", 6}, {1, "machineCountMin", 2}, {1, "autoscale", false},
	} {
		values := makeValues()
		values["nodeGroups"].([]any)[tc.group].(map[string]any)[tc.field] = tc.value
		var conflict *httpx.HTTPError
		if err := was.unchanged(values); !errors.As(err, &conflict) || conflict.Status != http.StatusConflict {
			t.Errorf("changed %s: %v, want 409", tc.field, err)
		}
	}
	if err := was.unchanged(nil); err == nil {
		t.Fatal("unreadable live settings matched")
	}
	if absent, err := expectedNodeGroups(nil); err != nil || absent.unchanged(nil) != nil {
		t.Errorf("unexpected check on unguarded call: %v", err)
	}
	for _, name := range []string{"!", "ab", "3workers", "WORKERS", "workers-", "batch"} {
		rows := input()
		rows[0].(map[string]any)["name"] = name
		var bad *httpx.HTTPError
		if _, err := parse(rows); !errors.As(err, &bad) || bad.Status != http.StatusBadRequest {
			t.Errorf("invalid or duplicate name %q: %v, want 400", name, err)
		}
	}
	for field, invalid := range map[string]any{
		"count": 1.5, "flavor_id": nil, "flavorId": "typo", "root_volume_gib": "40",
		"autoscale": "false", "min": 2, "image_variant": 5, "labels": map[string]any{"tier": false},
		"taints": []any{"a:NoSchedule", nil},
	} {
		rows := input()
		rows[0].(map[string]any)[field] = invalid
		var bad *httpx.HTTPError
		if _, err := parse(rows); !errors.As(err, &bad) || bad.Status != http.StatusBadRequest {
			t.Errorf("malformed %s: %v, want 400", field, err)
		}
	}
}
