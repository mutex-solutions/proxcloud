package pve

import "testing"

func TestRegisteredWorkerCensus(t *testing.T) {
	for _, tc := range []struct {
		name, vm, tags string
		ok             bool
	}{
		{"unrelated", "web", "", true}, {"worker", "pc-c-12345678-group-node", "", false}, {"renamed worker", "renamed", WorkerTagPrefix + "pc-c-12345678", false}, {"unknown name", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := fakeVMInventoryService(t, []ClusterResource{{VMID: 101, Type: "qemu", Node: "n1", Name: tc.vm, Tags: tc.tags, Pool: "pc-p1"}}, map[int]VMConfig{}, wholeClusterRoutes)
			if err := s.VerifyClusterWorkersGone(t.Context(), "p1", "pc-c-12345678", "pc-p1"); (err == nil) != tc.ok {
				t.Fatalf("census: %v", err)
			}
		})
	}
}
