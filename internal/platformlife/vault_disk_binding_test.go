package platformlife

import "testing"

func TestVaultDiskOfThisClaim(t *testing.T) {
	for _, mode := range []string{"match", "zone-less", "old enrollment", "new namespace", "other claim", "stale claim revision", "other PV", "PV of another claim", "still pending", "other CSI handle", "other zone", "foreign source", "unknown backing store", "resize", "wrong reclaim"} {
		t.Run(mode, func(t *testing.T) {
			f := newDiskFixture(t)
			o := &f.in.Status.Vault.Onboarding
			o.Phase, o.ClaimUID, o.ClaimVersion, o.ClassUID, o.ClaimGiB = vaultClaimPending, diskPVC, "created-rv", diskClass, 16
			name := "pvc-" + diskPVC
			uid := "00000000-0000-4000-8000-000000000005"
			h := "az1/pve1/local-lvm/vm-9999-" + name
			pvc := f.pvc
			meta := pvc["metadata"].(map[string]any)
			meta["resourceVersion"] = "bound-rv"
			meta["annotations"].(map[string]any)["volume.kubernetes.io/selected-node"] = "node-1"
			pvc["spec"].(map[string]any)["volumeName"] = name
			pvc["status"] = map[string]any{"phase": "Bound", "capacity": map[string]any{"storage": "16Gi"}}
			pv := boundStorePV(meta, name, uid, h, "16Gi")
			pv["kind"], pv["apiVersion"] = "PersistentVolume", "v1"
			switch mode {
			case "zone-less":
				h = "az1//local-lvm/vm-9999-" + name
				dig(pv, "spec", "csi").(map[string]any)["volumeHandle"] = h
				delete(pv["spec"].(map[string]any), "nodeAffinity")
			case "old enrollment":
				o.Operation = uid[:35] + "6"
			case "new namespace":
				o.NamespaceUID = uid[:35] + "6"
			case "other claim":
				meta["uid"] = uid
			case "stale claim revision":
				meta["resourceVersion"] = o.ClaimVersion
			case "other PV":
				pv["metadata"].(map[string]any)["name"] = "pvc-" + diskClass
			case "PV of another claim":
				dig(pv, "spec", "claimRef").(map[string]any)["uid"] = diskClass
			case "still pending":
				pvc["status"].(map[string]any)["phase"] = "Pending"
			case "other CSI handle":
				dig(pv, "spec", "csi").(map[string]any)["volumeHandle"] = h + "-old"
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
			want := mode == "match"
			if volume, handle, ok := f.in.vaultDisk("az1", 0, pvc, pv); ok != want || want && (volume != uid || handle != h) {
				t.Fatal("unexpected comparison")
			}
		})
	}
}
