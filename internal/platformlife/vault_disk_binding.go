package platformlife

import (
	"reflect"
)

// vaultDiskBirth describes original provisioner responses, not observed PV
// fields or an operator DTO. The stock CSI provisioner does not return these
// acknowledgements to this service. Never populate this structure by GET.
type vaultDiskBirth struct {
	Installation, Operation, Seal, NamespaceUID, ClassUID string
	Allocation                                            storeAllocation
}

// matches is only a consistency test of two independent sources. A match
// does not attest that the backing medium was newly allocated or untouched,
// nor that a workload, consumer, or bootstrap can be admitted. No status
// writer or API accepts a birth certificate. Limit this to a local system
// node in a verified region; shared-storage provenance needs separate proof.
func (w vaultDiskBirth) matches(in *Installation, region string, pvc, pv map[string]any) bool {
	if in == nil || in.Status.Vault == nil || !in.Spec.Vault.enabled() || (in.Spec.Vault.Replicas != 0 && in.Spec.Vault.Replicas != 1) || !nodeRE.MatchString(region) {
		return false
	}
	o, a := in.Status.Vault.Onboarding, w.Allocation
	if o.Phase != vaultClaimPending || o.ClaimGiB != in.Spec.Vault.SizeGiB || o.ClaimGiB < 16 || o.ClaimGiB > 4096 || !storeVersion(o.ClaimVersion) || !vaultUUIDs(o.Operation, o.NamespaceUID, o.ClassUID, o.ClaimUID, a.PVUID) || !vaultInstallationID.MatchString(w.Installation) || !vaultSealID.MatchString(w.Seal) || w.Installation != in.ID || w.Operation != o.Operation || w.NamespaceUID != o.NamespaceUID || w.ClassUID != o.ClassUID || w.Seal != in.Status.Vault.SealID {
		return false
	}
	pvName := "pvc-" + o.ClaimUID
	name := "raft-bao-" + in.ID + "-0"
	if a.ClaimUID != o.ClaimUID || a.ClaimRefUID != o.ClaimUID || a.Driver != csiDriver || a.Handle == "" || a.Handle != a.PVHandle || a.PVName != pvName || a.Bytes != int64(o.ClaimGiB)<<30 {
		return false
	}
	object := func(obj map[string]any, kind, ns, name, uid string) bool {
		meta, _ := obj["metadata"].(map[string]any)
		return obj["kind"] == kind && obj["apiVersion"] == "v1" && str(meta, "namespace") == ns && meta["name"] == name && meta["uid"] == uid && storeVersion(str(meta, "resourceVersion")) && !storeFieldPresent(meta, "ownerReferences", "deletionTimestamp", "deletionGracePeriodSeconds") && str(obj, "status", "phase") == "Bound"
	}
	if !object(pvc, "PersistentVolumeClaim", FeatureVault, name, o.ClaimUID) || !object(pv, "PersistentVolume", "", pvName, a.PVUID) || str(pvc, "metadata", "resourceVersion") == o.ClaimVersion {
		return false
	}
	labels, _ := dig(pvc, "metadata", "labels").(map[string]any)
	ann, _ := dig(pvc, "metadata", "annotations").(map[string]any)
	if !reflect.DeepEqual(labels, map[string]any{"installation": in.ID, "app": "proxcloud-vault"}) || ann["proxcloud.io/vault-operation"] != o.Operation || ann["proxcloud.io/namespace-uid"] != o.NamespaceUID || ann["helm.sh/resource-policy"] != "keep" || ann["argocd.argoproj.io/sync-options"] != "Prune=false" || str(ann, "volume.kubernetes.io/selected-node") == "" || storeFieldPresent(ann, "volume.beta.kubernetes.io/storage-class") {
		return false
	}
	for _, obj := range []map[string]any{pvc, pv} {
		s, _ := obj["spec"].(map[string]any)
		if s["storageClassName"] != "std" || s["volumeMode"] != "Filesystem" || !reflect.DeepEqual(s["accessModes"], []any{"ReadWriteOnce"}) || storeFieldPresent(s, "dataSource", "dataSourceRef", "selector", "volumeAttributesClassName", "mountOptions") {
			return false
		}
	}
	if str(pvc, "spec", "volumeName") != pvName || !storeQuantity(str(pvc, "spec", "resources", "requests", "storage"), o.ClaimGiB) || !storeQuantity(str(pvc, "status", "capacity", "storage"), o.ClaimGiB) || !storeQuantity(str(pv, "spec", "capacity", "storage"), o.ClaimGiB) || str(pv, "spec", "claimRef", "uid") != o.ClaimUID || str(pv, "spec", "claimRef", "namespace") != FeatureVault || str(pv, "spec", "claimRef", "name") != name || str(pv, "spec", "persistentVolumeReclaimPolicy") != "Delete" {
		return false
	}
	csi, _ := dig(pv, "spec", "csi").(map[string]any)
	if csi["driver"] != csiDriver || csi["volumeHandle"] != a.Handle || csi["fsType"] != "ext4" || storeFieldPresent(csi, "controllerPublishSecretRef", "controllerExpandSecretRef", "nodeStageSecretRef", "nodePublishSecretRef", "nodeExpandSecretRef") {
		return false
	}
	if ro, ok := csi["readOnly"]; ok && ro != false {
		return false
	}
	var nodes []string
	for _, u := range rollUnits(in.Spec.platformCluster()) {
		if u.Group == GroupSystem && u.Machines > 0 {
			nodes = append(nodes, u.Node)
		}
	}
	return a.placed(pv, region, in.Spec.Storage.Boot, nodes, false)
}
