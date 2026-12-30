package kamajik8s

import "testing"

func TestVaultClaimAdmission(t *testing.T) {
	r := VaultClaimRequest{InstallationID: "pi-0123abcd", Operation: storeClaimTestOp, NamespaceUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", SizeGiB: 1024}
	for _, mode := range []string{"stock", "canonical Ti", "selected-node", "prebound", "clone", "selector", "extra finalizer", "owner", "unexpected labels", "wrong size", "no RV", "unknown status"} {
		t.Run(mode, func(t *testing.T) {
			obj := r.object()
			meta := obj["metadata"].(map[string]any)
			spec := obj["spec"].(map[string]any)
			obj["status"] = map[string]any{"phase": "Pending"}
			meta["uid"], meta["resourceVersion"], meta["finalizers"] = storeClaimTestUID, storeClaimTestRV, []any{"kubernetes.io/pvc-protection"}
			if meta["name"] != "raft-bao-pi-0123abcd-0" || meta["namespace"] != "vault" {
				t.Fatal("not the stock chart identity")
			}
			switch mode {
			case "canonical Ti":
				spec["resources"].(map[string]any)["requests"].(map[string]any)["storage"] = "1Ti"
			case "selected-node":
				meta["annotations"].(map[string]any)["volume.kubernetes.io/selected-node"] = "x"
			case "prebound":
				spec["volumeName"] = "existing"
			case "selector":
				spec["selector"] = nil
			case "clone":
				spec["dataSource"] = nil
			case "extra finalizer":
				meta["finalizers"] = []any{"other"}
			case "owner":
				meta["ownerReferences"] = nil
			case "unexpected labels":
				meta["labels"].(map[string]any)["extra"] = "x"
			case "wrong size":
				spec["resources"].(map[string]any)["requests"].(map[string]any)["storage"] = "2Ti"
			case "no RV":
				delete(meta, "resourceVersion")
			case "unknown status":
				obj["status"].(map[string]any)["capacity"] = map[string]any{}
			}
			a, err := r.ConfirmPending(obj)
			if mode == "stock" || mode == "canonical Ti" {
				if err != nil || a.UID != storeClaimTestUID || a.ResourceVersion != storeClaimTestRV {
					t.Fatal("rejected stock admission")
				}
			} else if err == nil {
				t.Fatal("accepted mutation")
			}
		})
	}
}
