package admin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func conflictProvider(id, pool string) externalservice.ExternalService {
	return externalservice.ExternalService{ID: id, Name: id, Config: map[string]any{
		"network": map[string]any{"cidrPool": pool},
	}}
}

func conflictSnapshot(all []externalservice.ExternalService, live *peerRead, installations []platformlife.Installation, held map[string][]string) *peerConflicts {
	peers := make([]externalservice.PVEPeer, len(all))
	for i := range all {
		peers[i] = externalservice.PVEPeer{Network: all[i].PVENetworkConfig(), Held: held[all[i].ID]}
	}
	return newPeerConflicts(all, peers, collectPeerRanges(all, peers, installations, live), live, make([]peerSubnets, len(all)))
}

func TestPeeringConflictRanges(t *testing.T) {
	for _, tc := range []struct {
		what, address string
		network       map[string]any
		config        map[string]any
	}{
		{what: "tenant pool", address: "10.11.8.0/24", network: map[string]any{"cidrPool": "10.11.8.0/24"}},
		{what: "management network", address: "10.11.8.0/24"},
		{what: "node address", address: "10.11.8.5/32"},
		{what: "API address", address: "10.11.8.5/32"},
		{what: "installation API address", address: "10.11.8.5/32"},
		{what: "installation subnet", address: "10.11.8.0/24"},
		{what: "platform or service range", address: "10.11.8.0/24", network: map[string]any{"platformBlockedCidrs": []any{"10.11.8.0/24"}}},
		{what: "platform or service range", address: "10.11.8.0/24", config: map[string]any{"installerNetwork": map[string]any{"platformPrefix": "10.11.8.0/24"}}},
		{what: "load balancer range", address: "10.11.8.8/29", config: map[string]any{"installerNetwork": map[string]any{"loadBalancers": []any{"10.11.8.8-10.11.8.15"}}}},
		{what: "public service ingress", address: "10.11.8.5/32", config: map[string]any{"installerNetwork": map[string]any{"ingressAddresses": []any{"10.11.8.5"}}}},
		{what: "public endpoint", address: "10.11.8.5/32"},
		{what: "sandbox network", address: "10.11.8.0/24", network: map[string]any{"sandboxCidrs": []any{" 10.11.8.5/24 "}}},
		{what: "sandbox worker range", address: "10.11.8.8/29", config: map[string]any{"sandbox": map[string]any{"pool": "workers", "nodes": []any{"10.11.8.8-10.11.8.15"}}}},
		{what: "public network", address: "10.11.8.0/24", network: map[string]any{"publicNetworks": []any{map[string]any{"id": "wan", "cidr": "10.11.8.0/24", "ranges": []any{"10.11.8.10-10.11.8.20"}}}}},
		{what: "held public address", address: "10.11.8.5/32"},
		{what: "locally blocked range", address: "10.11.8.0/24", network: map[string]any{"blockedCidrs": []any{"10.11.8.0/24"}}},
		{what: "peer fence is not a conflict", network: map[string]any{"peerBlockedCidrs": []any{"10.11.0.0/16"}}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			for _, ids := range [][2]string{{"A", "B"}, {"B", "A"}} {
				a, b := ids[0], ids[1]
				all := []externalservice.ExternalService{conflictProvider(a, "10.11.0.0/16"), conflictProvider(b, "10.12.0.0/16")}
				for k, v := range tc.network {
					all[1].Config["network"].(map[string]any)[k] = v
				}
				for k, v := range tc.config {
					all[1].Config[k] = v
				}
				live := &peerRead{nodes: map[string]*peerNodes{a: {complete: true}, b: {complete: true}}}
				var installations []platformlife.Installation
				held := map[string][]string{}
				kind := tc.what
				switch tc.what {
				case "management network":
					live.nodes[b] = &peerNodes{complete: true, cidrs: []string{tc.address}, managementEnd: 1, nodeEnd: 1}
				case "node address":
					live.nodes[b] = &peerNodes{complete: true, cidrs: []string{tc.address}, nodeEnd: 1}
				case "API address":
					live.nodes[b].cidrs = []string{tc.address}
				case "installation API address", "installation subnet":
					in := platformlife.Installation{ServiceID: b}
					if tc.what == "installation subnet" {
						in.Spec.Network.Prefix = tc.address
						kind = "platform or service range"
					} else {
						in.Spec.PVEAPIURL = "https://10.11.8.5"
						live.apis = map[string][]netip.Addr{in.Spec.PVEAPIURL: {netip.MustParseAddr("10.11.8.5")}}
					}
					installations = append(installations, in)
				case "public endpoint":
					live.public = []peerEndpoint{{b, []netip.Addr{netip.MustParseAddr("10.11.8.5")}}}
					kind = "public service ingress"
				case "held public address":
					held[b] = []string{"10.11.8.5"}
				}
				c := conflictSnapshot(all, live, installations, held)
				got := c.Between(a, b)
				if got != c.Between(b, a) || (tc.address == "" && got != "") || (tc.address != "" && (!strings.Contains(got, kind+" "+tc.address) || !strings.Contains(got, "10.11.0.0/16"))) {
					t.Fatalf("%s, %s: %q", a, b, got)
				}
				if tc.what == localBlock && !strings.Contains(got, "portal's peer fence") {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestPeeringConflictThirdGateway(t *testing.T) {
	all := []externalservice.ExternalService{conflictProvider("A", "10.11.0.0/16"), conflictProvider("B", "10.12.0.0/16"), conflictProvider("C", "10.12.1.0/24")}
	live := &peerRead{nodes: map[string]*peerNodes{"A": {complete: true}, "B": {complete: true}, "C": {complete: true}}}
	for _, providers := range [][]externalservice.ExternalService{all, {all[2], all[1], all[0]}} {
		c := conflictSnapshot(providers, live, nil, nil)
		if c.Between("B", "C") == "" || c.Between("A", "B") != "" || c.Between("A", "C") != "" {
			t.Fatal("unrelated pairs were not independent")
		}
	}
	all[2].Config["network"].(map[string]any)["peering"] = map[string]any{"gateway": map[string]any{"node": "pve"}}
	slices.Reverse(all)
	c := conflictSnapshot(all, live, nil, nil)
	if got := c.Between("A", "B"); !strings.Contains(got, `10.12.1.0/24 of "C", which already has a peering gateway`) || got != c.Between("B", "A") || c.Between("A", "C") != "" {
		t.Fatalf("third gateway: %q; A–C: %q", got, c.Between("A", "C"))
	}
}

func TestPeeringConflictInvalidPool(t *testing.T) {
	live := &peerRead{nodes: map[string]*peerNodes{"A": {complete: true}, "B": {complete: true}}}
	for _, pool := range []string{"", "not-a-pool", "fd00::/64", "192.0.2.0/24", "10.0.0.0/7", "100.64.0.0/10"} {
		c := conflictSnapshot([]externalservice.ExternalService{conflictProvider("A", "172.16.0.0/12"), conflictProvider("B", pool)}, live, nil, nil)
		if got := c.Between("A", "B"); !strings.Contains(got, "private IPv4") || c.Incomplete("B") != "" {
			t.Errorf("pool %q: %q, incomplete %q", pool, got, c.Incomplete("B"))
		}
	}
}

func TestPGPeeringConflictInventory(t *testing.T) {
	db := templateUpdatesDB(t)
	esRepo := externalservice.NewRepo(db)
	h := &Handler{repo: NewRepo(db), esSvc: externalservice.NewService(esRepo, textcrypt.New("fixture-key"))}
	var failure atomic.Int32
	ctx := t.Context()
	for idx, id := range []string{"A", "B", "C"} {
		cluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("unexpected write %s %s", r.Method, r.URL.Path)
				http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
				return
			}
			switch strings.TrimPrefix(r.URL.Path, "/api2/json") {
			case "/cluster/status":
				fmt.Fprintf(w, `{"data":[{"type":"node","name":"pve","ip":"192.0.2.%d"}]}`, idx+2)
			case "/nodes/pve/network":
				if id == "B" && failure.Load() == 1 {
					http.Error(w, "fixture-secret", http.StatusServiceUnavailable)
					return
				}
				fmt.Fprintf(w, `{"data":[{"iface":"vmbr0","address":"192.0.2.%d","cidr":"192.0.2.0/24"}]}`, idx+2)
			case "/access/permissions":
				path := r.URL.Query().Get("path")
				if id == "B" && failure.Load() == 2 && path == "/sdn/zones/old" {
					fmt.Fprintf(w, `{"data":{%q:{}}}`, path)
				} else {
					fmt.Fprintf(w, `{"data":{%q:{"Sys.Audit":1,"SDN.Audit":1}}}`, path)
				}
			case "/access/acl":
				fmt.Fprint(w, `{"data":[{"path":"/sdn/zones/old","type":"token","ugid":"fixture","roleid":"audit","propagate":1}]}`)
			case "/cluster/sdn/vnets", "/cluster/sdn/vnets/foreign/subnets":
				if r.URL.Query().Get("pending") != "1" {
					t.Error("read would miss a staged deletion")
				}
				switch {
				case id != "B" || failure.Load() != 0:
					fmt.Fprint(w, `{"data":[]}`)
				case strings.HasSuffix(r.URL.Path, "/vnets"):
					fmt.Fprint(w, `{"data":[{"vnet":"foreign","zone":"old","state":"deleted","alias":"tenant-label"}]}`)
				default:
					fmt.Fprint(w, `{"data":[{"cidr":"10.11.8.0/24","state":"deleted"}]}`)
				}
			default:
				t.Errorf("unexpected read %s", r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(cluster.Close)
		es := conflictProvider(id, fmt.Sprintf("10.%d.0.0/16", idx+11))
		es.Config["provider"], es.Config["apiUrl"], es.Config["tokenId"] = "proxmox", cluster.URL, "fixture"
		if err := db.C(externalServiceCollection).Upsert(ctx, id, pgdoc.M{"type": "CLOUD", "name": id, "config": es.Config, "secret": pgdoc.M{"tokenSecret": "fixture-secret"}}); err != nil {
			t.Fatal(err)
		}
	}
	for mode, want := range []string{"live subnet 10.11.8.0/24", "node or management addresses", "SDN subnets", "resolve a Proxmox API endpoint"} {
		failure.Store(int32(mode))
		if mode == 3 {
			// A broken alternate endpoint must not be hidden by the working primary.
			if _, err := db.C(externalServiceCollection).SetByID(ctx, "B", pgdoc.M{"config.apiUrls": []string{"https://unresolvable.invalid"}}, nil); err != nil {
				t.Fatal(err)
			}
		}
		c, err := h.peeringConflicts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := c.Between("A", "B")
		if !strings.Contains(got, want) || strings.Contains(got, "fixture-secret") || strings.Contains(got, "tenant-label") || got != c.Between("B", "A") || c.Between("A", "C") != "" {
			t.Errorf("mode %d: A–B %q, A–C %q", mode, got, c.Between("A", "C"))
		}
		if mode > 0 && (!strings.Contains(c.Incomplete("B"), want) || !strings.Contains(got, "could not be checked")) {
			t.Errorf("mode %d: incomplete %q, conflict %q", mode, c.Incomplete("B"), got)
		}
	}
}
