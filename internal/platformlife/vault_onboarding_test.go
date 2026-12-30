package platformlife

import "testing"

func TestVaultFreshIntentOnlyOneVoter(t *testing.T) {
	for _, what := range []string{"valid", "missing release", "HA", "retained seal", "orphan provider", "prior mount", "old request", "maintenance store missing", "foreign layout"} {
		t.Run(what, func(t *testing.T) {
			in := vaultSpecFixture(t)
			v := *in.Spec.Vault
			in.Spec.Vault = nil
			in.Status.Phase = PhaseReady
			in.Status.BOM = &BOMRef{Release: "fixture"}
			in.Status.StoreBootstrapDone = true
			in.Status.Providers = &ProviderIDs{ObjectStorage: "s3"}
			in.ProvisionedBy = ByPortal
			sec := &Secrets{ID: in.ID}
			b := vaultBOM(t)
			switch what {
			case "missing release":
				b = embedded(t)
			case "HA":
				v.Replicas = 3
			case "retained seal":
				sec.Vault = &VaultSeal{Generation: "old"}
			case "orphan provider":
				in.Status.Providers.Vault = "orphan"
			case "prior mount":
				in.Status.Volumes = []Volume{{PVC: "vault/old"}}
			case "old request":
				in.Spec.Vault = &v
			case "maintenance store missing":
				in.Status.StoreBootstrapDone = false
			case "foreign layout":
				in.ProvisionedBy = ByInstaller
			}
			err := vaultFreshSpec(in, sec, v, b)
			if (err == nil) != (what == "valid") {
				in.Spec.Vault = &v
				t.Fatalf("wrong admission: %v, spec: %v", err, in.Validate())
			}
		})
	}
}

func TestVaultFreshPlacement(t *testing.T) {
	node := map[string]any{"metadata": map[string]any{"labels": map[string]any{GroupLabel: GroupSystem}}, "spec": map[string]any{}, "status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}
	if freshSystemNode(nil) || !freshSystemNode([]map[string]any{node}) {
		t.Fatal("wrong ready system placement")
	}
	node["spec"] = map[string]any{"unschedulable": true}
	if freshSystemNode([]map[string]any{node}) {
		t.Fatal("cordoned node")
	}
	node["spec"] = map[string]any{"taints": []any{map[string]any{"effect": "NoSchedule"}}}
	if freshSystemNode([]map[string]any{node}) {
		t.Fatal("tainted node")
	}
}
