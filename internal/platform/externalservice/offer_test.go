package externalservice

import "testing"

func TestOffered(t *testing.T) {
	for provider, names := range map[string][]string{
		"proxmox": {"compute", "volume", "load-balancer"}, "kamaji": {"kubernetes", "kubernetes-gpu"},
		"dbaas": {"database"}, "ceph-s3": {"object-store"}, "rustfs": {"object-store"},
		"sandbox": {"sandbox", "functions"}, "truenas": {"shares"}, "registry": {"registry"},
		"powerdns": {"dns"}, "dns-hosted": {"dns"},
	} {
		es := ExternalService{Config: map[string]any{"provider": provider}}
		for _, name := range names {
			if !es.Offered(name) || !es.CanSetOffer(name) {
				t.Errorf("%s: %s must be offered by default and have a switch", provider, name)
			}
		}
	}
	for _, closed := range []any{[]string{"kubernetes-gpu"}, []any{"kubernetes-gpu"}} {
		k := ExternalService{Config: map[string]any{"provider": "kamaji", "notOffered": closed}}
		if k.Offered(OfferKubernetesGPUs) || !k.Offered("kubernetes") || k.CanSetOffer("gpu") {
			t.Fatal("the GPU switch must be independent of new clusters")
		}
	}
	es := ExternalService{Config: map[string]any{"provider": "proxmox"}}
	es.Config["notOffered"] = []any{"compute"}
	if es.Offered("compute") || !es.Offered("volume") || !es.ServiceEnabledInRegion("compute", "r") {
		t.Fatal("closing servers changed other products or inventory")
	}
	es.Config["services"] = map[string]any{"compute": map[string]any{"r": false}}
	es.Config["notOffered"] = []string{}
	if !es.Offered("compute") || es.ServiceEnabledInRegion("compute", "r") {
		t.Fatal("reading and creation are independent")
	}
	if es.Offered("server-import") || !es.CanSetOffer("server-import") || (&ExternalService{Config: map[string]any{"provider": "kamaji"}}).CanSetOffer("server-import") {
		t.Fatal("customer disks must be opt-in on Proxmox only")
	}
	migration := map[string]any{"toolISO": "tools.iso"}
	es.Config["migration"] = migration
	if es.Offered("server-import") {
		t.Fatal("having the ISO turned on customer disks")
	}
	migration["customerFiles"] = true
	if !es.Offered("server-import") {
		t.Fatal("explicit opt-in ignored")
	}
}
