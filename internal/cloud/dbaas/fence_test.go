package dbaas

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

// databaseReaches evaluates the fence as Cilium does for an address outside the database cluster.
func databaseReaches(t *testing.T, policy map[string]any, addr, port string) bool {
	t.Helper()
	a := netip.MustParseAddr(addr)
	for _, r := range policy["spec"].(map[string]any)["egress"].([]any) {
		rule := r.(map[string]any)
		if p, ok := rule["toPorts"].([]any); ok && p[0].(map[string]any)["ports"].([]any)[0].(map[string]any)["port"] != port {
			continue
		}
		to, _ := rule["toCIDR"].([]any)
		for _, c := range to {
			if netip.MustParsePrefix(c.(string)).Contains(a) {
				return true
			}
		}
		sets, _ := rule["toCIDRSet"].([]any)
		for _, s := range sets {
			set := s.(map[string]any)
			open := netip.MustParsePrefix(set["cidr"].(string)).Contains(a)
			for _, e := range set["except"].([]any) {
				open = open && !netip.MustParsePrefix(e.(string)).Contains(a)
			}
			if open {
				return true
			}
		}
	}
	return false
}

func publicFence(api *fakeAPI, endpoint string) *Service {
	cfg := testConfig()
	cfg.EgressFence, cfg.EgressPublic = true, true
	if endpoint != "" {
		cfg.Backup = BackupConfig{Endpoint: endpoint, Bucket: "cnpg-backups"}
	}
	s := NewWithAPI(api, cfg, "svc-dbaas")
	s.SetBlockedRanges(func(context.Context) ([]string, error) { return []string{"203.0.114.0/24"}, nil })
	return s
}

// The sync fences every project that has databases, also those from before the key: public addresses and the backup store
// stay open, and nothing else of the site.
func TestSyncEgressFencePublic(t *testing.T) {
	old := lookupStore
	t.Cleanup(func() { lookupStore = old })
	lookupStore = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host != "s3.example.com" {
			return nil, errors.New("no such host")
		}
		return []netip.Addr{netip.MustParseAddr("10.20.0.5"), netip.MustParseAddr("::ffff:10.20.0.6")}, nil
	}
	api := newFakeAPI()
	for id, project := range map[string]string{"pc-d-1": "p1", "pc-d-2": "p2"} {
		api.apps["argocd/"+id] = map[string]any{"metadata": map[string]any{"name": id, "namespace": "argocd",
			"labels": map[string]any{LabelProject: project, LabelService: "svc-dbaas", LabelManagedBy: ManagedByValue}}}
	}
	for endpoint, store := range map[string][2]string{
		"http://10.20.0.5:9000":  {"10.20.0.5", "9000"},
		"http://s3.example.com":  {"10.20.0.6", "80"},
		"https://s3.example.com": {"10.20.0.5", "443"},
	} {
		s := publicFence(api, endpoint)
		if err := s.cfg.Validate(); err != nil {
			t.Fatalf("%s: %v", endpoint, err)
		}
		if err := s.SyncEgressFence(t.Context()); err != nil {
			t.Fatal(err)
		}
		fences := api.crs["ciliumnetworkpolicies"]
		if len(fences) != 2 || fences[key("pc-db-p2", EgressFencePolicyName)] == nil {
			t.Fatalf("fences: %v", fences)
		}
		np := fences[key("pc-db-p1", EgressFencePolicyName)]
		if !databaseReaches(t, np, store[0], store[1]) || !databaseReaches(t, np, "1.1.1.1", "5432") {
			t.Errorf("%s: the backup store or a public address is closed", endpoint)
		}
		for addr, port := range map[string]string{store[0]: "22", "10.0.0.4": "8006", "192.168.1.1": "443", "169.254.169.254": "80",
			"100.64.0.1": "443", "127.0.0.1": "80", "203.0.114.9": "443", "fd00::1": "443", "2606:4700::1111": "443"} {
			if databaseReaches(t, np, addr, port) {
				t.Errorf("%s: %s port %s is open", endpoint, addr, port)
			}
		}
		// The fixed rules of the fence come first and unchanged; CloudNativePG needs the API server.
		egress := np["spec"].(map[string]any)["egress"].([]any)
		strict := egressFencePolicy("p1", "svc-dbaas", testConfig())["spec"].(map[string]any)["egress"].([]any)
		if !reflect.DeepEqual(egress[:len(strict)], strict) {
			t.Errorf("the fixed rules changed: %v", egress)
		}
	}
	// A store whose name does not resolve now: the fence that is there stays, because one without the store stops the archive.
	api.ops = nil
	if err := publicFence(api, "https://gone.example.com").SyncEgressFence(t.Context()); err == nil || len(api.ops) != 0 {
		t.Errorf("a store without an address: %v, wrote %v", err, api.ops)
	}
	// Without the key nothing is written.
	if err := NewWithAPI(api, testConfig(), "svc-dbaas").SyncEgressFence(t.Context()); err != nil || len(api.ops) != 0 {
		t.Errorf("no fence asked for: %v, wrote %v", err, api.ops)
	}
}

func TestPublicFenceRefusesAStoreInTheCluster(t *testing.T) {
	for endpoint, ok := range map[string]bool{
		"http://192.0.2.5:9000": true, "https://s3.example.com": true, "": true,
		"http://store:9000": false, "http://store.minio.svc:9000": false, "http://store.minio.svc.cluster.local.:9000": false, "192.0.2.5:9000": false,
	} {
		if p := publicFence(newFakeAPI(), endpoint).cfg.BackupFenceProblem(); (p == "") != ok || !ok && !strings.Contains(p, "outside the database cluster") {
			t.Errorf("%q: %q", endpoint, p)
		}
	}
}
