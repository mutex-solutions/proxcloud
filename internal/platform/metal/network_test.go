package metal

import "testing"

func TestMetalNetworkRequest(t *testing.T) {
	for _, tt := range []struct {
		cidr, ip string
		ok       bool
	}{
		{"10.2.3.0/24", "10.2.3.8", true}, {"172.16.0.0/12", "172.31.1.2", true},
		{"192.168.1.0/30", "192.168.1.2", true}, {"0.0.0.0/0", "10.2.3.8", false},
		{"10.2.3.4/24", "10.2.3.8", false}, {"10.2.3.0/31", "10.2.3.1", false},
		{"172.16.0.0/11", "172.16.8.9", false}, {"192.168.0.0/15", "192.168.8.9", false},
		{"10.2.3.0/24", "10.2.4.1", false}, {"203.0.113.0/24", "203.0.113.11", false},
		{"fd00::/64", "fd00::1", false}, {"10.2.3.0/24", "::ffff:10.2.3.8", false},
	} {
		in := NetworkRequest{ProjectID: "p1", ServiceID: "svc", VNet: "vnet", Generation: 1, Revision: 1, CIDR: tt.cidr, IP: tt.ip}
		if got := in.Validate() == nil; got != tt.ok {
			t.Errorf("%s in %s: accepted=%v, want %v", tt.ip, tt.cidr, got, tt.ok)
		}
	}
}
