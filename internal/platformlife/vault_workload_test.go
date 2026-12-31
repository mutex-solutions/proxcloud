package platformlife

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type vaultInventory map[string]map[string]any

func (v vaultInventory) GetNamespace(_ context.Context, n string) (map[string]any, error) {
	return v[n], nil
}
func (v vaultInventory) GetCore(_ context.Context, p, ns, n string) (map[string]any, error) {
	return v[p+"/"+ns+"/"+n], nil
}
func (v vaultInventory) GetClusterScoped(_ context.Context, g, version, p, n string) (map[string]any, error) {
	return v[g+"/"+version+"/"+p+"/"+n], nil
}

func vaultWorkloadFixture(t *testing.T) (*Installation, *Secrets, *textcrypt.BlobKeys, vaultInventory) {
	t.Helper()
	in := vaultSpecFixture(t)
	sec := &Secrets{ID: in.ID}
	keys := testCertKeys(t)
	if err := in.PrepareVaultSeal(keys, sec, true); err != nil {
		t.Fatal(err)
	}
	v := in.Spec.Vault
	uid := func(i int) string { return fmt.Sprintf("10000000-0000-4000-a000-%012x", i) }
	w := VaultWorkload{Host: v.Host, Address: v.Address, SizeGiB: v.SizeGiB, ClusterID: uid(1), NamespaceUID: uid(2), ClaimUID: uid(3), VolumeUID: uid(4), SealSecretUID: uid(5), VolumeHandle: "site/pve1/local/fixture", ServerCASum: strings.Repeat("1", 64), ClientCertSum: strings.Repeat("2", 64)}
	in.Status.Vault.Workload = w
	in.Status.StoreBootstrapDone = true
	obj := func(kind, name, ns, id string) map[string]any {
		return map[string]any{"kind": kind, "apiVersion": "v1", "metadata": map[string]any{"name": name, "namespace": ns, "uid": id}}
	}
	cn, pn, sn := "raft-bao-"+in.ID+"-0", "pvc-"+w.ClaimUID, "bao-"+in.ID+"-seal-"+in.Status.Vault.SealID
	ns := obj("Namespace", "vault", "", w.NamespaceUID)
	c := obj("PersistentVolumeClaim", cn, "vault", w.ClaimUID)
	p := obj("PersistentVolume", pn, "", w.VolumeUID)
	s := obj("Secret", sn, "vault", w.SealSecretUID)
	c["metadata"].(map[string]any)["labels"] = map[string]any{"app": "proxcloud-vault", "installation": in.ID}
	c["spec"] = map[string]any{"volumeName": pn, "storageClassName": "std", "accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "16Gi"}}}
	c["status"] = map[string]any{"phase": "Bound"}
	p["spec"] = map[string]any{"claimRef": map[string]any{"name": cn, "namespace": "vault", "uid": w.ClaimUID}, "csi": map[string]any{"driver": csiDriver, "volumeHandle": w.VolumeHandle}, "capacity": map[string]any{"storage": "16Gi"}}
	p["status"] = map[string]any{"phase": "Bound"}
	s["type"] = "Opaque"
	s["immutable"] = true
	if err := sec.Vault.withKey(keys, in.ID, in.Status.Vault.SealID, func(key []byte) error {
		s["data"] = map[string]any{"current.key": base64.StdEncoding.EncodeToString(key)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return in, sec, keys, vaultInventory{"vault": ns, "persistentvolumeclaims/vault/" + cn: c, "/v1/persistentvolumes/" + pn: p, "secrets/vault/" + sn: s}
}

func TestVaultRecordedMounts(t *testing.T) {
	for _, target := range []string{"match", "Namespace", "PersistentVolumeClaim", "PersistentVolume", "Secret", "driver", "handle", "claimRef", "deleting", "mutable", "foreign key", "missing key", "lost secret"} {
		t.Run(target, func(t *testing.T) {
			in, sec, keys, wl := vaultWorkloadFixture(t)
			for k, o := range wl {
				if o["kind"] == target {
					o["metadata"].(map[string]any)["uid"] = "recreated"
				}
				if o["kind"] == "PersistentVolume" {
					switch target {
					case "deleting":
						o["metadata"].(map[string]any)["deletionTimestamp"] = "now"
					case "handle", "driver":
						dig(o, "spec", "csi").(map[string]any)[map[string]string{"driver": "driver", "handle": "volumeHandle"}[target]] = "other"
					case "claimRef":
						dig(o, "spec", "claimRef").(map[string]any)["uid"] = "other"
					}
				}
				if o["kind"] == "Secret" {
					switch target {
					case "mutable":
						o["immutable"] = false
					case "foreign key":
						o["data"] = map[string]any{"current.key": base64.StdEncoding.EncodeToString(make([]byte, 32))}
					case "missing key":
						sec.Vault = nil
					case "lost secret":
						delete(wl, k)
					}
				}
			}
			if err := in.verifyVaultMounts(t.Context(), wl, sec, keys, in.recordedVault()); (err == nil) != (target == "match") {
				t.Fatalf("unexpected inventory result: %v", err)
			}
		})
	}
}

func TestVaultProviderNeverOffered(t *testing.T) {
	in, sec, keys, _ := vaultWorkloadFixture(t)
	es, err := in.StagedVaultProvider("az1")
	if err != nil {
		t.Fatal(err)
	}
	if ref, ok := es.StagedVaultReference(); !ok || ref.InstallationID != in.ID || ref.Region != "az1" || es.Secret != nil || es.AttachToNewProjects() || !es.IsDisabled() {
		t.Fatal("preview not closed")
	}
	es.Status = "PUBLIC"
	if _, ok := es.StagedVaultReference(); ok {
		t.Fatal("public reference accepted")
	}
	es.Status = "DISABLED"
	delete(es.Config, "services")
	if _, ok := es.StagedVaultReference(); ok {
		t.Fatal("missing service defaults open")
	}
	in.Status.Providers = &ProviderIDs{Vault: "saved"}
	run := &Run{InstallationID: in.ID, Kind: RunApply}
	for _, change := range []func(){func() { in.Spec.Vault.PortalSources[0] = "other" }, func() { in.Status.Vault.Workload.VolumeUID = "changed" }, func() { in.Status.Providers.Vault = "changed" }} {
		before := vaultCheckpoint(in, sec)
		change()
		if err := before.check(keys, run, in, sec); err != ErrVaultPreserved {
			t.Fatal("checkpoint changed immutable state")
		}
	}
	in.Status.Vault = nil
	if !in.vaultRecorded() || in.dataRefusal(RunRemove, true) != ErrVaultPreserved {
		t.Fatal("orphaned provider lost")
	}
	if _, err := in.StagedVaultProvider("az1"); err == nil {
		t.Fatal("no workload needed")
	}
}
