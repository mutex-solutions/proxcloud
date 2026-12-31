package platformlife

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"reflect"
	"slices"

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
