package platformlife

import "reflect"

// vaultDisk checks that the claim this onboarding created for voter i is bound to
// the disk the site's provisioner made for it, and returns the volume's UID and handle.
//
// The stock CSI driver sends its answers to Kubernetes, not to the portal, so
// the volume is read back. That is safe because the claim UID came from our own
// 201: the volume and the Proxmox disk are named after it, so neither can be
// older than the claim. A disk that held a Vault before would still not pass:
// OpenBao skips the first-start file on it, and the login that only this file
// creates is refused (vaultInstall.verify). The boot store is node-local
// (checkVaultClaimCapacity), so the handle must name a node.
func (in *Installation) vaultDisk(region string, i int, pvc, pv map[string]any) (volumeUID, handle string, ok bool) {
	if in == nil || in.Status.Vault == nil || !in.Spec.Vault.enabled() || !nodeRE.MatchString(region) {
		return "", "", false
	}
	o, req := in.Status.Vault.Onboarding, in.vaultNames().claim(i)
	claim := o.claim(i)
	volumeUID, handle = str(pv, "metadata", "uid"), str(pv, "spec", "csi", "volumeHandle")
	if o.ClaimGiB != in.Spec.Vault.SizeGiB || !storeVersion(claim.ClaimVersion) || !vaultUUIDs(o.Operation, o.NamespaceUID, o.ClassUID, claim.ClaimUID, volumeUID) {
		return "", "", false
	}
	pvName := "pvc-" + claim.ClaimUID
	name := req.Name()
	object := func(obj map[string]any, kind, ns, name, uid string) bool {
		meta, _ := obj["metadata"].(map[string]any)
		return obj["kind"] == kind && obj["apiVersion"] == "v1" && str(meta, "namespace") == ns && meta["name"] == name && meta["uid"] == uid && storeVersion(str(meta, "resourceVersion")) && !storeFieldPresent(meta, "ownerReferences", "deletionTimestamp", "deletionGracePeriodSeconds") && str(obj, "status", "phase") == "Bound"
	}
	if !object(pvc, "PersistentVolumeClaim", FeatureVault, name, claim.ClaimUID) || !object(pv, "PersistentVolume", "", pvName, volumeUID) || str(pvc, "metadata", "resourceVersion") == claim.ClaimVersion {
		return "", "", false
	}
	labels, _ := dig(pvc, "metadata", "labels").(map[string]any)
	ann, _ := dig(pvc, "metadata", "annotations").(map[string]any)
	if !reflect.DeepEqual(labels, req.Labels()) || ann["proxcloud.io/vault-operation"] != o.Operation || ann["proxcloud.io/namespace-uid"] != o.NamespaceUID || str(ann, "volume.kubernetes.io/selected-node") == "" || storeFieldPresent(ann, "volume.beta.kubernetes.io/storage-class") {
		return "", "", false
	}
	for _, obj := range []map[string]any{pvc, pv} {
		s, _ := obj["spec"].(map[string]any)
		if s["storageClassName"] != "std" || s["volumeMode"] != "Filesystem" || !reflect.DeepEqual(s["accessModes"], []any{"ReadWriteOnce"}) || storeFieldPresent(s, "dataSource", "dataSourceRef", "selector", "volumeAttributesClassName", "mountOptions") {
			return "", "", false
		}
	}
	if str(pvc, "spec", "volumeName") != pvName || !storeQuantity(str(pvc, "spec", "resources", "requests", "storage"), o.ClaimGiB) || !storeQuantity(str(pvc, "status", "capacity", "storage"), o.ClaimGiB) || !storeQuantity(str(pv, "spec", "capacity", "storage"), o.ClaimGiB) || str(pv, "spec", "claimRef", "uid") != claim.ClaimUID || str(pv, "spec", "claimRef", "namespace") != FeatureVault || str(pv, "spec", "claimRef", "name") != name || str(pv, "spec", "persistentVolumeReclaimPolicy") != "Delete" {
		return "", "", false
	}
	csi, _ := dig(pv, "spec", "csi").(map[string]any)
	if csi["driver"] != csiDriver || csi["fsType"] != "ext4" || storeFieldPresent(csi, "controllerPublishSecretRef", "controllerExpandSecretRef", "nodeStageSecretRef", "nodePublishSecretRef", "nodeExpandSecretRef") {
		return "", "", false
	}
	if ro, ok := csi["readOnly"]; ok && ro != false {
		return "", "", false
	}
	var nodes []string
	for _, u := range rollUnits(in.Spec.platformCluster()) {
		if u.Group == GroupSystem && u.Machines > 0 {
			nodes = append(nodes, u.Node)
		}
	}
	if !(storeAllocation{PVName: pvName, Handle: handle}).placed(pv, region, in.Spec.Storage.Boot, nodes, false) {
		return "", "", false
	}
	return volumeUID, handle, true
}
