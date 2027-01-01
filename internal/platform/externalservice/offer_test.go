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

func TestOfferedLBHTTPIsOptInOnProxmox(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  map[string]any
		want bool
	}{
		{"missing", map[string]any{"provider": "proxmox"}, false},
		{"not in notOffered", map[string]any{"provider": "proxmox", "notOffered": []any{"compute"}}, false},
		{"off", map[string]any{"provider": "proxmox", "lbHttpRouting": false}, false},
		{"null", map[string]any{"provider": "proxmox", "lbHttpRouting": nil}, false},
		{"string", map[string]any{"provider": "proxmox", "lbHttpRouting": "true"}, false},
		{"number", map[string]any{"provider": "proxmox", "lbHttpRouting": 1}, false},
		{"object", map[string]any{"provider": "proxmox", "lbHttpRouting": map[string]any{"offered": true}}, false},
		{"another provider", map[string]any{"provider": "kamaji", "lbHttpRouting": true}, false},
		{"no provider", map[string]any{"lbHttpRouting": true}, false},
		{"on", map[string]any{"provider": "proxmox", "lbHttpRouting": true}, true},
		{"on without new load balancers", map[string]any{"provider": "proxmox", "lbHttpRouting": true, "notOffered": []any{"load-balancer"}}, true},
	} {
		es := ExternalService{Config: tc.cfg}
		if got, want := es.CanSetOffer(OfferLBHTTP), tc.cfg["provider"] == "proxmox"; got != want {
			t.Errorf("%s: CanSetOffer = %v, want %v", tc.name, got, want)
		}
		if got := es.Offered(OfferLBHTTP); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		if closed := len(es.NotOffered()) > 0 && es.NotOffered()[0] == "load-balancer"; es.Offered("load-balancer") == closed {
			t.Errorf("%s: the offer of load balancers changed", tc.name)
		}
	}
}

func TestOfferedServerMediaIsSeparateAndOptIn(t *testing.T) {
	es := &ExternalService{Config: map[string]any{"provider": "proxmox"}}
	m := map[string]any{"storage": "pc-media"}
	es.Config["media"] = m
	if !es.CanSetOffer(OfferServerMedia) || es.Offered(OfferServerMedia) {
		t.Fatal("the store alone must not enable the offer")
	}
	if s := es.PVEMediaSettings(); s.MaxGiB != 8 || s.MaxPerProject != 10 || s.URLMaxHours != 6 {
		t.Fatalf("incorrect limits: %+v", s)
	}
	m["offered"] = true
	if !es.Offered(OfferServerMedia) {
		t.Fatal("the offer switch is ignored")
	}
	for _, key := range []string{"isoStorage", "importStorage", "backupStorage", "metadata"} {
		es.Config[key] = m["storage"]
		if key == "metadata" {
			es.Config[key] = map[string]any{"isoStorage": m["storage"]}
		}
		if es.Offered(OfferServerMedia) {
			t.Fatalf("shared %s storage must disqualify the offer", key)
		}
		delete(es.Config, key)
	}
}
