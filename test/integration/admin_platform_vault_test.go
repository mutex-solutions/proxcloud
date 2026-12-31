//go:build integration

package integration

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// An older preparation could leave a saved host edit frozen behind the Vault
// lifecycle guard. Only restoring the live placement may pass the normal PUT.
func TestPlatformVaultPreparedPlacementRepair(t *testing.T) {
	seed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/cluster.x-k8s.io/v1beta2/namespaces/pc-platform/machinedeployments" {
			t.Errorf("unexpected seed request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"items":[{"metadata":{"name":"pc-platform-system-pve2","generation":1,"labels":{"proxcloud.io/node-group":"system"}},"spec":{"replicas":1},"status":{"observedGeneration":1,"replicas":1,"upToDateReplicas":1,"readyReplicas":1,"availableReplicas":1}}]}`)
	}))
	t.Cleanup(seed.Close)
	ctx := t.Context()
	db, store, _, call := platformStoreRig(t, "https://127.0.0.1:1")
	store.Keys = mailKeys(t)
	const base = "/admin/platform/installations"
	var created struct{ Data platformlife.Installation }
	if err := json.Unmarshal([]byte(call("POST", base, platformObjectStoreBody(0, storePair), 200)), &created); err != nil {
		t.Fatal(err)
	}
	in := &created.Data
	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	in.Status.Phase, in.Status.StoreBootstrapDone = platformlife.PhaseReady, true
	in.Status.BOM = &platformlife.BOMRef{SHA256: cur.SHA256, Release: cur.Release}
	in.Status.Providers = &platformlife.ProviderIDs{ObjectStorage: "s3"}
	in.Status.Seed = &platformlife.SeedStatus{APIServer: seed.URL, CACert: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: seed.Certificate().Raw}))}
	in.Spec.Vault = &platformlife.VaultSpec{Enabled: true, Host: "vault.example.org", SizeGiB: 16, SnapshotBudgetGiB: 8,
		Address: netip.MustParseAddr(in.Spec.ObjectStore.GatewayIP).Next().String(), PortalSources: []string{netip.MustParsePrefix(in.Spec.Seed.APISources[0]).Addr().Next().String() + "/32"}}
	sec := &platformlife.Secrets{ID: in.ID, SeedKubeconfig: &platformlife.SeedKubeconfig{Token: textcrypt.New("test-key").Encrypt("test-seed")}}
	if err := in.PrepareVaultSeal(store.Keys, sec, true); err != nil {
		t.Fatal(err)
	}
	in.Status.Vault.Onboarding = platformlife.VaultOnboarding{Phase: "namespace_prepared", Operation: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", NamespaceUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"}
	if err := db.C(platformlife.SecretCollection).Upsert(ctx, in.ID, sec); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C(platformlife.InstallationCollection).Replace(ctx, in.ID, in); err != nil {
		t.Fatal(err)
	}
	put := func(want int) {
		t.Helper()
		body := mustJSON(map[string]any{"name": in.Name, "rev": in.Rev, "spec": in.Spec})
		call("PUT", base+"/"+in.ID, string(body), want)
	}
	// In-place callback edits must not change the comparison baseline.
	_, _, err = store.Update(ctx, in.ID, in.Rev, false, func(next platformlife.Installation) (*platformlife.Installation, error) {
		next.Spec.Clusters[0].NodeGroups[0].Nodes[0] = "pve2"
		next.Spec.Vault.SizeGiB++
		return &next, nil
	})
	if err != platformlife.ErrVaultPreserved {
		t.Fatal("allowed an in-place Vault edit", err)
	}
	g := &in.Spec.Clusters[0].NodeGroups[0]
	g.Nodes[0] = "pve3"
	put(409)
	g.Nodes[0] = "pve2"
	in.Spec.Vault.SizeGiB++
	put(409)
	in.Spec.Vault.SizeGiB--
	put(200)
	got, err := store.Get(ctx, in.ID)
	if err != nil || got.Rev != in.Rev+1 || !reflect.DeepEqual(got.Spec, in.Spec) || !reflect.DeepEqual(got.Status, in.Status) {
		t.Fatal("the placement repair did not preserve the prepared installation", err)
	}
	after, err := store.Secrets(ctx, in.ID)
	if err != nil || after == nil || !reflect.DeepEqual(after.Vault, sec.Vault) {
		t.Fatal("the placement repair changed the seal", err)
	}
	in.Rev = got.Rev
	g.Nodes[0] = "pve1"
	put(409)
}
