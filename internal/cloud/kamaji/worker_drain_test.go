package kamaji

import "testing"

func TestWorkerDrainIdentity(t *testing.T) {
	m := machine("c", "workers", "old", "Running", 1)
	meta, spec, status := m["metadata"].(map[string]any), m["spec"].(map[string]any), m["status"].(map[string]any)
	meta["uid"], meta["namespace"], meta["deletionTimestamp"] = "machine-uid", "pc-p1", ago(0)
	spec["clusterName"], spec["providerID"] = "c", "proxmox://worker"
	ref := map[string]any{"apiGroup": infraGroup, "kind": "ProxmoxMachine", "name": "infra"}
	spec["infrastructureRef"] = ref
	status["nodeRef"] = map[string]any{"name": "node"}
	status["addresses"] = []any{map[string]any{"type": "InternalIP", "address": "192.0.2.10"}}
	api, svc := replaceSetup(t, m)
	check := func(want bool) {
		t.Helper()
		_, targets, err := svc.WorkerDrains(t.Context(), "p1", "c")
		if err != nil || (len(targets) == 1) != want || want && targets["node"] != (WorkerDrain{"old", "machine-uid", "infra", "proxmox://worker", "192.0.2.10"}) {
			t.Fatalf("got %+v, %v; want target %t", targets, err, want)
		}
	}
	check(true)
	for _, tc := range []struct {
		obj   map[string]any
		field string
	}{{meta, "uid"}, {meta, "deletionTimestamp"}, {meta, "namespace"}, {spec, "providerID"}, {ref, "kind"}, {ref, "apiGroup"}, {status, "addresses"}} {
		v := tc.obj[tc.field]
		delete(tc.obj, tc.field)
		check(false)
		tc.obj[tc.field] = v
	}
	api.crs["machines"] = append(api.crs["machines"], m)
	if d, targets, err := svc.WorkerDrains(t.Context(), "p1", "c"); err == nil || d != nil || targets != nil {
		t.Fatal("ambiguous node accepted")
	}
}
