package kamaji

import "testing"

func TestMetalWorkerCeiling(t *testing.T) {
	for _, name := range []string{"14 at maximum", "15 by live maximum", "15 by desired maximum", "stale deployment", "missing deployment", "missing max", "fractional count", "partially ready", "deleting", "per-group network", "negative share", "unknown share", "15 across groups"} {
		t.Run(name, func(t *testing.T) {
			g := map[string]any{"name": "workers", "machineImageId": "pve=101", "autoscale": true, "machineCountMax": 13}
			vals := map[string]any{"nodeGroups": []any{g}}
			ann := map[string]any{AnnotationMaxSize: "14"}
			meta := map[string]any{"name": "c-workers-pve", "labels": map[string]any{labelNodeGroup: "workers", labelClusterName: "c"}, "annotations": ann}
			status := map[string]any{"replicas": 2, "readyReplicas": 2, "upToDateReplicas": 2}
			md := map[string]any{"metadata": meta, "spec": map[string]any{"replicas": 2}, "status": status}
			mds := []map[string]any{md}
			switch name {
			case "15 by live maximum":
				ann[AnnotationMaxSize] = "15"
			case "15 by desired maximum":
				g["machineCountMax"] = 15
			case "stale deployment":
				mds = append(mds, md)
			case "missing deployment":
				mds = nil
			case "missing max":
				delete(ann, AnnotationMaxSize)
			case "fractional count":
				g["machineCountMax"] = 3.5
			case "partially ready":
				status["readyReplicas"] = 1
			case "deleting":
				meta["deletionTimestamp"] = "now"
			case "per-group network":
				g["addresses"] = []any{"10.0.0.1"}
			case "negative share":
				g["machinePlacementMax"] = map[string]any{"pve": -1}
			case "unknown share":
				g["machinePlacementMax"] = map[string]any{"other": 13}
			case "15 across groups":
				vals["nodeGroups"] = []any{g, map[string]any{"name": "cpu", "machineImageId": "pve=102", "machineCount": 1}}
				mds = append(mds, map[string]any{"metadata": map[string]any{"name": "c-cpu-pve", "labels": map[string]any{labelNodeGroup: "cpu", labelClusterName: "c"}}, "spec": map[string]any{"replicas": 1}, "status": map[string]any{"replicas": 1, "readyReplicas": 1, "upToDateReplicas": 1}})
			}
			n, err := workerCeiling("c", vals, mds, 14)
			if name == "14 at maximum" {
				if err != nil || n != 14 {
					t.Fatal(n, err)
				}
			} else if err == nil {
				t.Fatal("passed", n)
			}
		})
	}
}
