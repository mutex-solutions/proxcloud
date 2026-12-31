package platformlife

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"reflect"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// VaultWorkload identifies the installation's private workload. All fields are
// non-secret. Generic run checkpoints cannot populate or change this record.
type VaultWorkload struct {
	Host          string `json:"host"`
	Address       string `json:"address"`
	SizeGiB       int    `json:"sizeGiB"`
	ClusterID     string `json:"clusterId"`
	NamespaceUID  string `json:"namespaceUid"`
	ClaimUID      string `json:"claimUid"`
	VolumeUID     string `json:"volumeUid"`
	VolumeHandle  string `json:"volumeHandle"`
	SealSecretUID string `json:"sealSecretUid"`
	ServerCASum   string `json:"serverCaSha256"`
	ClientCertSum string `json:"clientCertSha256"`
}

type vaultWorkloadReader interface {
	GetNamespace(context.Context, string) (map[string]any, error)
	GetCore(context.Context, string, string, string) (map[string]any, error)
	GetClusterScoped(context.Context, string, string, string, string) (map[string]any, error)
}

var _ vaultWorkloadReader = (*kamajik8s.Client)(nil)

func (in *Installation) recordedVault() *RenderVault {
	v, st := in.Spec.Vault, in.Status.Vault
	if !v.enabled() || st == nil || !vaultInstallationID.MatchString(in.ID) || !vaultSealID.MatchString(st.SealID) {
		return nil
	}
	w := st.Workload
	if v.Host != w.Host || v.Address != w.Address || v.SizeGiB != w.SizeGiB || w.SizeGiB < 16 || w.SizeGiB > 4096 || v.Replicas < 0 || v.Replicas > 1 ||
		!vaultClusterID.MatchString(w.ClusterID) || w.VolumeHandle == "" || !sha256Hex.MatchString(w.ServerCASum) || !sha256Hex.MatchString(w.ClientCertSum) {
		return nil
	}
	seen := map[string]bool{}
	for _, uid := range []string{w.NamespaceUID, w.ClaimUID, w.VolumeUID, w.SealSecretUID} {
		if !vaultClusterID.MatchString(uid) || seen[uid] {
			return nil
		}
		seen[uid] = true
	}
	r := &RenderVault{Host: w.Host, Address: w.Address, SizeGiB: w.SizeGiB, TLS: v.TLS, SealID: st.SealID, PortalSources: slices.Clone(v.PortalSources)}
	// Enrollment creates the edge's TLS Secret in a ready installation. Before
	// that, the edge could not start and would hold every run at the Vault wave.
	if st.Native.TLSSecretUID != "" {
		r.Native = v.Native
	}
	if _, err := r.privateEndpoint(); err != nil {
		return nil
	}
	return r
}

// vaultNode is the Proxmox node that holds the recorded Vault disk, "" before
// there is one: the handle is region/node/storage/disk.
func (in *Installation) vaultNode() string {
	if in.Status.Vault == nil {
		return ""
	}
	parts := strings.Split(in.Status.Vault.Workload.VolumeHandle, "/")
	if len(parts) < 4 {
		return ""
	}
	return parts[1]
}

// recordedVaultDisk: pv is the disk that the onboarding recorded, by every ID of it.
func (in *Installation) recordedVaultDisk(pv map[string]any) bool {
	w := in.Status.Vault.Workload
	return str(pv, "metadata", "name") == "pvc-"+w.ClaimUID && str(pv, "metadata", "uid") == w.VolumeUID && dig(pv, "metadata", "deletionTimestamp") == nil &&
		str(pv, "spec", "claimRef", "name") == "raft-bao-"+in.ID+"-0" && str(pv, "spec", "claimRef", "uid") == w.ClaimUID &&
		str(pv, "spec", "csi", "driver") == csiDriver && str(pv, "spec", "csi", "volumeHandle") == w.VolumeHandle
}

// vaultVolumes compares every volume of namespace vault with the record. A
// Vault that runs has its recorded disk and no other; without one, a volume
// that has the name of a voter's claim is a stop signal, never evidence that
// it can be adopted. A data slot stands between the two parts: raft-r2-bao-pi-…
func (in *Installation) vaultVolumes(pvs []map[string]any) error {
	settled, found := in.vaultHeld() == nil, false
	for _, pv := range pvs {
		if str(pv, "spec", "claimRef", "namespace") != FeatureVault {
			continue
		}
		claim := str(pv, "spec", "claimRef", "name")
		switch {
		case settled && in.recordedVaultDisk(pv):
			found = true
		case settled:
			return permanent(CodeVaultPreserved, "The volume %s of claim vault/%s is not the recorded disk of this platform's Vault. Find out what made it before the next Apply; do not delete the recorded one.", str(pv, "metadata", "name"), claim)
		case strings.HasPrefix(claim, "raft-") && strings.Contains(claim, "bao-pi-"):
			return permanent(CodeVaultPreserved, "%s", ErrVaultPreserved.Error())
		}
	}
	if settled && !found {
		return permanent(CodeVaultPreserved, "The platform cluster no longer has the recorded Vault disk, volume pvc-%s. No run goes on without it.", in.Status.Vault.Workload.ClaimUID)
	}
	return nil
}

// vaultDiskKept makes that comparison before a run writes anything. A cluster
// that does not answer is no reason to stop here: the Apply may be its repair,
// and stage workload-platform compares again.
func (x *acq) vaultDiskKept(ctx context.Context) error {
	if x.in.Status.Vault == nil {
		return nil
	}
	_, wl, err := x.clusters(ctx)
	if err != nil {
		return nil
	}
	pvs, err := wl.ListPersistentVolumes(ctx)
	if err != nil {
		return nil
	}
	err = x.in.vaultVolumes(pvs)
	x.unchanged = err != nil
	return err
}

// vaultChartBefore is the Vault component as it is recorded, while the voter
// still runs a chart before the BOM's, else nil. A sync proves nothing: the
// chart updates OnDelete, so the voter takes it only when its pod is made again.
//
// Only the pod template is compared: a chart that changes just the voter's
// ConfigMap needs a checksum of it in the template to be seen here.
func (x *acq) vaultChartBefore(ctx context.Context) (*ComponentStatus, error) {
	c := x.bom.Feature(FeatureVault)
	i := slices.IndexFunc(x.in.Status.Components, func(s ComponentStatus) bool { return s.Name == FeatureVault })
	if c == nil || i < 0 {
		return nil, nil
	}
	row := x.in.Status.Components[i]
	if row.Version == c.Chart.Version && row.Digest == c.Chart.Digest {
		return nil, nil
	}
	_, wl, err := x.clusters(ctx)
	if err != nil {
		return nil, err
	}
	name := "bao-" + x.in.ID
	set, err := wl.GetCR(ctx, "apps", "v1", "statefulsets", FeatureVault, name)
	if err != nil {
		return nil, classify(CodeWorkloadUnreachable, err)
	}
	pod, err := wl.GetCore(ctx, "pods", FeatureVault, name+"-0")
	if err != nil {
		return nil, classify(CodeWorkloadUnreachable, err)
	}
	revision := str(set, "status", "updateRevision")
	if revision != "" && dig(set, "metadata", "generation") == dig(set, "status", "observedGeneration") && str(pod, "metadata", "labels", "controller-revision-hash") == revision &&
		dig(pod, "metadata", "deletionTimestamp") == nil && condition(pod, "Ready") == "True" {
		return nil, nil
	}
	return &row, nil
}

// VaultMaintenanceClient establishes private mTLS for maintenance, not tenant
// access. wl must be the workload client derived from this installation. A
// read cannot adopt a disk, mint a key, create a Secret or replay bootstrap.
func (in *Installation) VaultMaintenanceClient(ctx context.Context, wl *kamajik8s.Client, sec *Secrets, keys *textcrypt.BlobKeys, ca, cert, key []byte) (*vault.Client, error) {
	if wl == nil {
		return nil, ErrVaultPreserved
	}
	return in.vaultMaintenanceClient(ctx, wl, sec, keys, ca, cert, key)
}

func (in *Installation) vaultMaintenanceClient(ctx context.Context, wl vaultWorkloadReader, sec *Secrets, keys *textcrypt.BlobKeys, ca, cert, key []byte) (*vault.Client, error) {
	r := in.recordedVault()
	if r == nil || wl == nil || sec == nil || sec.ID != in.ID || !in.Spec.ObjectStore.enabled() || !in.Status.StoreBootstrapDone {
		return nil, ErrVaultPreserved
	}
	w := in.Status.Vault.Workload
	sum := func(v []byte) string { h := sha256.Sum256(v); return hex.EncodeToString(h[:]) }
	if sum(ca) != w.ServerCASum || sum(cert) != w.ClientCertSum {
		return nil, ErrVaultPreserved
	}
	if err := in.verifyVaultMounts(ctx, wl, sec, keys, r); err != nil {
		return nil, err
	}
	c, err := r.PrivateClient(ca, cert, key)
	if err != nil {
		return nil, ErrVaultPreserved
	}
	if err := c.VerifyActive(ctx, w.ClusterID); err != nil {
		c.CloseIdleConnections()
		return nil, ErrVaultPreserved
	}
	return c, nil
}

func (in *Installation) verifyVaultMounts(ctx context.Context, wl vaultWorkloadReader, sec *Secrets, keys *textcrypt.BlobKeys, r *RenderVault) error {
	w := in.Status.Vault.Workload
	match := func(obj map[string]any, kind, name, ns, uid string) bool {
		return obj["apiVersion"] == "v1" && obj["kind"] == kind && str(obj, "metadata", "name") == name && str(obj, "metadata", "namespace") == ns && str(obj, "metadata", "uid") == uid && dig(obj, "metadata", "deletionTimestamp") == nil
	}
	ns, err := wl.GetNamespace(ctx, FeatureVault)
	if err != nil || !match(ns, "Namespace", FeatureVault, "", w.NamespaceUID) {
		return ErrVaultPreserved
	}
	claim := "raft-bao-" + in.ID + "-0"
	pvName := "pvc-" + w.ClaimUID
	pvc, err := wl.GetCore(ctx, "persistentvolumeclaims", FeatureVault, claim)
	if err != nil || !match(pvc, "PersistentVolumeClaim", claim, FeatureVault, w.ClaimUID) ||
		str(pvc, "metadata", "labels", "installation") != in.ID || str(pvc, "metadata", "labels", "app") != "proxcloud-vault" ||
		str(pvc, "spec", "volumeName") != pvName || str(pvc, "status", "phase") != "Bound" || str(pvc, "spec", "storageClassName") != "std" ||
		!reflect.DeepEqual(dig(pvc, "spec", "accessModes"), []any{"ReadWriteOnce"}) || !storeQuantity(str(pvc, "spec", "resources", "requests", "storage"), r.SizeGiB) {
		return ErrVaultPreserved
	}
	pv, err := wl.GetClusterScoped(ctx, "", "v1", "persistentvolumes", pvName)
	if err != nil || !match(pv, "PersistentVolume", pvName, "", w.VolumeUID) || str(pv, "status", "phase") != "Bound" ||
		str(pv, "spec", "claimRef", "uid") != w.ClaimUID || str(pv, "spec", "claimRef", "namespace") != FeatureVault || str(pv, "spec", "claimRef", "name") != claim ||
		str(pv, "spec", "csi", "driver") != csiDriver || str(pv, "spec", "csi", "volumeHandle") != w.VolumeHandle || !storeQuantity(str(pv, "spec", "capacity", "storage"), r.SizeGiB) {
		return ErrVaultPreserved
	}
	name := "bao-" + in.ID + "-seal-" + r.SealID
	secret, err := wl.GetCore(ctx, "secrets", FeatureVault, name)
	if err != nil || !match(secret, "Secret", name, FeatureVault, w.SealSecretUID) || secret["type"] != "Opaque" || secret["immutable"] != true {
		return ErrVaultPreserved
	}
	data, _ := secret["data"].(map[string]any)
	encoded, _ := data["current.key"].(string)
	if len(data) != 1 || len(encoded) != base64.StdEncoding.EncodedLen(32) {
		return ErrVaultPreserved
	}
	mount, err := base64.StdEncoding.Strict().DecodeString(encoded)
	defer clear(mount)
	if err != nil || sec.Vault.withKey(keys, in.ID, r.SealID, func(k []byte) error {
		if subtle.ConstantTimeCompare(k, mount) != 1 {
			return ErrVaultPreserved
		}
		return nil
	}) != nil {
		return ErrVaultPreserved
	}
	return nil
}
