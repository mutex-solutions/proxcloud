package project

import (
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

func TestMetalSubnetEligible(t *testing.T) {
	in := metal.NetworkRequest{VNet: "v1", CIDR: "10.2.3.0/24"}
	for _, tt := range []struct {
		pool, mode, public string
		want               bool
	}{
		{"10.2.0.0/16", pve.IsolationEVPN, "v2", true}, {"10.2.0.0/16", pve.IsolationEVPN, "v1", false},
		{"10.2.0.0/16", pve.IsolationShared, "v2", false}, {"10.1.0.0/16", pve.IsolationEVPN, "v2", false},
		{"10.2.3.0/25", pve.IsolationEVPN, "v2", false},
	} {
		cfg := externalservice.PVENetwork{CIDRPool: tt.pool, Isolation: tt.mode, PublicNetworks: []externalservice.PVEPublicNetwork{{ID: tt.public}}}
		if got := metalSubnetEligible(cfg, in); got != tt.want {
			t.Errorf("%+v: eligible=%v", tt, got)
		}
	}
}
