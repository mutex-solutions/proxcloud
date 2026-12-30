package platformlife

import "testing"

func TestVaultDiskBirthNotInventory(t *testing.T) {
	for _, mode := range []string{"match", "missing original ack", "foreign seal", "old enrollment", "new namespace", "new class", "other claim", "stale claim revision", "other PV", "other CSI handle", "other zone", "foreign source", "unknown backing store", "resize", "wrong reclaim"} {
		t.Run(mode, func(t *testing.T) {
			f := newDiskFixture(t)
			o := &f.in.Status.Vault.Onboarding
			o.Phase, o.ClaimUID, o.ClaimVersion, o.ClassUID, o.ClaimGiB = vaultClaimPending, diskPVC, "created-rv", diskClass, 16
			name := "pvc-" + diskPVC
			uid := "00000000-0000-4000-8000-000000000005"
			h := "az1/pve1/local-lvm/vm-9999-" + name
			birth := vaultDiskBirth{Installation: f.in.ID, Operation: diskOp, NamespaceUID: diskNS, ClassUID: diskClass, Seal: "seal-1", Allocation: storeAllocation{ClaimUID: diskPVC, ClaimRefUID: diskPVC, Driver: csiDriver, Handle: h, Bytes: 16 << 30, PVName: name, PVUID: uid, PVHandle: h}}
			pvc := f.pvc
			meta := pvc["metadata"].(map[string]any)
			meta["resourceVersion"] = "bound-rv"
			meta["annotations"].(map[string]any)["volume.kubernetes.io/selected-node"] = "node-1"
			pvc["spec"].(map[string]any)["volumeName"] = name
			pvc["status"] = map[string]any{"phase": "Bound", "capacity": map[string]any{"storage": "16Gi"}}
			pv := boundStorePV(meta, name, uid, h, "16Gi")
			pv["kind"], pv["apiVersion"] = "PersistentVolume", "v1"
			switch mode {
			case "missing original ack":
				birth.Allocation = storeAllocation{}
			case "foreign seal":
				birth.Seal = "other"
			case "old enrollment":
				birth.Operation = diskNS
			case "new namespace":
				birth.NamespaceUID = diskPVC
			case "new class":
				birth.ClassUID = diskNS
			case "other claim":
				meta["uid"] = uid
			case "stale claim revision":
				meta["resourceVersion"] = o.ClaimVersion
			case "other PV":
				pv["metadata"].(map[string]any)["uid"] = diskClass
			case "other CSI handle":
				dig(pv, "spec", "csi").(map[string]any)["volumeHandle"] = h + ".raw"
			case "other zone":
				pv["spec"].(map[string]any)["nodeAffinity"] = storeAffinity("pve2")
			case "foreign source":
				pvc["spec"].(map[string]any)["dataSourceRef"] = nil
			case "unknown backing store":
				f.in.Spec.Storage.Boot = "other"
			case "resize":
				o.ClaimGiB = 32
			case "wrong reclaim":
				pv["spec"].(map[string]any)["persistentVolumeReclaimPolicy"] = "Retain"
			}
			if birth.matches(f.in, "az1", pvc, pv) != (mode == "match") {
				t.Fatal("unexpected comparison")
			}
		})
	}
}
