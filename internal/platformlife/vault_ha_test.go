package platformlife

import (
	"strings"
	"testing"
)

func TestVaultHAPlacement(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		replicas, floor, memory int
		nodes                   []string
		ok                      bool
	}{
		{"legacy", 0, 1, 1280, nil, true}, {"single", 1, 1, 1280, nil, true},
		{"one host", 3, 3, 1280, []string{"a"}, false}, {"duplicate", 3, 3, 1280, []string{"a", "b", "a"}, false},
		{"floor", 3, 2, 1280, []string{"a", "b", "c"}, false}, {"memory", 3, 3, 1279, []string{"a", "b", "c"}, false},
		{"two voters", 2, 3, 1280, []string{"a", "b", "c"}, false}, {"three", 3, 3, 1280, []string{"a", "b", "c"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := vaultPlacement(tc.replicas, tc.floor, tc.memory, tc.nodes); got != tc.ok {
				t.Fatalf("placement = %t, want %t", got, tc.ok)
			}
		})
	}
}

func TestVaultHADraftAndFences(t *testing.T) {
	in := vaultSpecFixture(t)
	in.Spec.Vault.Replicas = 3
	g := in.group(GroupSystem)
	g.Count, g.Nodes = 3, []string{"pve1", "pve2", "pve3"}
	validate := func(want bool) {
		t.Helper()
		err := in.Validate()
		if want && err != nil || !want && (err == nil || !strings.Contains(err.Error(), "spec.vault")) {
			t.Fatalf("unexpected validation result: %v", err)
		}
	}
	validate(true)
	g.Autoscale = scale(2, 5)
	validate(false)
	g.Autoscale = nil
	if in.dataRefusal(RunApply, true) != ErrVaultUnavailable || len(in.VaultProblems()) == 0 || embedded(t).For(in.Spec).Feature(FeatureVault) != nil {
		t.Fatal("draft activated a production workload")
	}
	in.Status.Vault = &VaultStatus{SealID: "recorded"}
	validate(false)
	if in.recordedVault() != nil || in.dataRefusal(RunApply, true) != ErrVaultPreserved || in.dataRefusal(RunRemove, true) != ErrVaultPreserved {
		t.Fatal("recorded identity permitted adoption or removal")
	}
}

func TestVaultHAClosedRender(t *testing.T) {
	b := vaultBOM(t).forFeatures(FeatureObjectStore, FeatureVault)
	c := *b.Feature(FeatureVault)
	in := vaultInput(t)
	g := &in.Cluster.NodeGroups[0]
	g.Nodes, g.Count = []string{"pve1", "pve2", "pve3"}, 3
	for _, tc := range []struct {
		replicas      int
		stage         string
		bootstrap, ok bool
	}{
		{0, "", false, true}, {1, "", true, true}, {1, "seed", false, false},
		{2, "seed", true, false}, {3, "", false, false}, {3, "seed", true, true},
		{3, "join-one", false, true}, {3, "complete", false, true}, {3, "complete", true, false}, {3, "grow", false, false},
	} {
		in.Vault.Replicas, in.Vault.HAStage, in.Vault.Bootstrap = tc.replicas, tc.stage, tc.bootstrap
		values, err := vaultChartValues(b, c, in)
		if (err == nil) != tc.ok {
			t.Fatalf("%+v: %v", tc, err)
		}
		if tc.ok && tc.replicas == 3 && (values["replicas"] != 3 || values["haStage"] != tc.stage) {
			t.Fatal("HA stage lost in render")
		}
		if tc.ok && tc.replicas < 2 && (len(values) != 9 || values["haStage"] != nil) {
			t.Fatal("changed legacy chart values")
		}
	}
}
