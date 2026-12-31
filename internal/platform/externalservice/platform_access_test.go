package externalservice

import (
	"reflect"
	"testing"
)

func TestNormalizePlatformAccess(t *testing.T) {
	cfg := map[string]any{"provider": "proxmox", "network": map[string]any{
		"cidrPool": "192.0.2.0/26", "publicNetworks": []any{map[string]any{"id": "public", "cidr": "192.0.2.64/26"}},
	}, "installerNetwork": map[string]any{
		"loadBalancers":    []any{"192.0.2.160-192.0.2.180"},
		"ingress":          "192.0.2.145",
		"ingressAddresses": []any{"192.0.2.145", "192.0.2.146"},
	}, "sandbox": map[string]any{"snat": "192.0.2.200"}}
	es := &ExternalService{Config: cfg}
	s := &Service{}
	for _, value := range []any{
		nil, "", map[string]any{}, map[string]any{"cidrs": nil}, map[string]any{"cidrs": []any{}, "enabled": "false"},
		map[string]any{"cidrs": []any{}, "source": "seed"}, map[string]any{"cidrs": []any{false}},
	} {
		cfg["platformAccess"] = value
		if err := s.NormalizePlatformAccess(t.Context(), es); err == nil {
			t.Errorf("accepted %v", value)
		}
	}
	for _, bad := range []string{"", "not an address", "::1/128", "0.0.0.0/0", "192.0.2.0/23", "192.0.2.131/28", "192.0.2.5", "192.0.2.100/32", "192.0.2.128/26", "192.0.2.145", "192.0.2.146", "192.0.2.200"} {
		cfg["platformAccess"] = map[string]any{"cidrs": []any{bad}}
		if err := s.NormalizePlatformAccess(t.Context(), es); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	cfg["platformAccess"] = map[string]any{"cidrs": []any{"192.0.2.140", "192.0.2.140/32", "192.0.2.224/27"}}
	if err := s.NormalizePlatformAccess(t.Context(), es); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg["platformAccess"], map[string]any{"enabled": true, "cidrs": []any{"192.0.2.140/32", "192.0.2.224/27"}}) {
		t.Fatal(cfg["platformAccess"])
	}
	site := &platformSite{}
	if _, err := site.addresses([]string{"192.0.2.0/24"}); err != nil {
		t.Fatal(err)
	}
	list := []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4", "192.0.2.5", "192.0.2.6", "192.0.2.7", "192.0.2.8"}
	if _, err := site.addresses(list); err != nil {
		t.Fatal(err)
	}
	if _, err := site.addresses(append(list, "192.0.2.9")); err == nil {
		t.Fatal("accepted nine addresses")
	}
}
