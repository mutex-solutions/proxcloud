package externalservice

import (
	"slices"
	"testing"
)

func TestReservedDomains(t *testing.T) {
	rows := []ExternalService{
		{Config: map[string]any{"provider": "sandbox", installationKey: "pi-1", "sandbox": map[string]any{
			"domain": "fn.example.net", "functions": map[string]any{"publicEdge": map[string]any{"domain": "edge.example.net"}}}}},
		{Config: map[string]any{"provider": ProviderHostedDNS, "siteZone": "dns.example.net"}},
		{Config: map[string]any{"provider": "registry", "registry": map[string]any{"host": "cr.example.net"}}},
		{Config: map[string]any{"provider": "vault", "vault": map[string]any{"host": "vault.example.net"}}},
		{Config: map[string]any{"provider": "ceph-s3", "s3Endpoint": "https://S3.example.net:7480/", "s3WebsiteEndpoint": "sites.example.net"}},
		{Config: map[string]any{"provider": "proxmox"}},
	}
	want := []string{"fn.example.net", "edge.example.net", "dns.example.net", "cr.example.net", "vault.example.net", "s3.example.net", "sites.example.net"}
	if got := ReservedDomains(rows, ""); !slices.Equal(got, want) {
		t.Errorf("all: %q", got)
	}
	if got := ReservedDomains(rows, "pi-1"); !slices.Equal(got, slices.Delete(slices.Clone(want), 1, 2)) {
		t.Errorf("without the own edge: %q", got)
	}
	if got := ReservedDomains(rows, "pi-2"); !slices.Equal(got, want) {
		t.Errorf("another installation: %q", got)
	}
}
