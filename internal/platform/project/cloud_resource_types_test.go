package project

import (
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestRegionResourceTypesAdvertisesLoadBalancerOnlyForNewOrders(t *testing.T) {
	for _, tc := range []struct {
		name, provider, status, region string
		network, closed, retainedOnly  bool
		want                           int
	}{
		{name: "compute-a", provider: "proxmox", region: "r", network: true, want: 1},
		{name: "compute-b", provider: "proxmox", region: "r", network: true, closed: true},
		{name: "network off", provider: "proxmox", region: "r"},
		{name: "different region", provider: "proxmox", region: "other", network: true},
		{name: "retained rows only", provider: "proxmox", region: "r", retainedOnly: true},
		{name: "disabled provider", provider: "proxmox", region: "r", network: true, status: externalservice.StatusDisabled},
		{name: "not Proxmox", provider: "other", region: "r", network: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			services := map[string]any{"compute": map[string]any{"r": true}, "network": map[string]any{"r": tc.network}}
			if tc.retainedOnly {
				services = nil
			}
			es := &externalservice.ExternalService{ID: tc.name, Status: tc.status, Config: map[string]any{"provider": tc.provider, "region": "r", "services": services}}
			if tc.closed {
				es.Config["notOffered"] = []string{"load-balancer"}
			}
			types := regionResourceTypes(es, tc.region, services)
			count := len(slices.DeleteFunc(types, func(kind string) bool { return kind != cloud.TypeLoadBalancer }))
			if count != tc.want {
				t.Fatalf("%s advertised %d load-balancer types, want %d", tc.name, count, tc.want)
			}
		})
	}
}
