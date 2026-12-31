package admin

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// The blocked networks of an installation: a save adds what is missing and records it; a later save takes off the
// recorded entries the settings no longer need, and never one the operator wrote; the order of the list is kept.
func TestFence(t *testing.T) {
	need := func(want ...string) func([]string) []string {
		return func(fenced []string) []string {
			return slices.DeleteFunc(slices.Clone(want), func(c string) bool { return slices.Contains(fenced, c) })
		}
	}
	for _, tt := range []struct {
		name                                        string
		blocked, own, need                          []string
		wantNext, wantRecord, wantAdded, wantRemove []string
	}{
		{name: "a first save", blocked: []string{"op/24"}, need: []string{"a/32", "b/28"},
			wantNext: []string{"op/24", "a/32", "b/28"}, wantRecord: []string{"a/32", "b/28"}, wantAdded: []string{"a/32", "b/28"}},
		{name: "the same settings again", blocked: []string{"op/24", "a/32"}, own: []string{"a/32"}, need: []string{"a/32"},
			wantNext: []string{"op/24", "a/32"}, wantRecord: []string{"a/32"}},
		{name: "a mistyped prefix set right", blocked: []string{"lan/32", "op/24", "lan/28"}, own: []string{"lan/32", "lan/28"}, need: []string{"a/32"},
			wantNext: []string{"op/24", "a/32"}, wantRecord: []string{"a/32"}, wantAdded: []string{"a/32"}, wantRemove: []string{"lan/32", "lan/28"}},
		{name: "the operator's entry is never removed", blocked: []string{"op/24"}, need: nil,
			wantNext: []string{"op/24"}},
		{name: "an entry the operator wrote as well is not recorded", blocked: []string{"a/32"}, need: []string{"a/32"},
			wantNext: []string{"a/32"}},
		{name: "a recorded entry taken off by hand comes back when needed", blocked: []string{"op/24"}, own: []string{"a/32"}, need: []string{"a/32"},
			wantNext: []string{"op/24", "a/32"}, wantRecord: []string{"a/32"}, wantAdded: []string{"a/32"}},
		{name: "nothing is needed any more", blocked: []string{"a/32", "op/24"}, own: []string{"a/32"},
			wantNext: []string{"op/24"}, wantRemove: []string{"a/32"}},
	} {
		next, record, added, removed := fence(tt.blocked, tt.own, need(tt.need...))
		if !slices.Equal(next, tt.wantNext) || !slices.Equal(record, tt.wantRecord) || !slices.Equal(added, tt.wantAdded) || !slices.Equal(removed, tt.wantRemove) {
			t.Errorf("%s: list %v, record %v, added %v, removed %v", tt.name, next, record, added, removed)
		}
	}
}

// A public pool may be narrower than its network. Addresses still held by a server count too.
func TestPeerFencePublicConflicts(t *testing.T) {
	peers := []externalservice.PVEPeer{{Name: "west", Held: []string{"203.0.113.5"},
		Network: externalservice.PVENetwork{PublicNetworks: []externalservice.PVEPublicNetwork{{
			ID: "wan", CIDR: "203.0.113.0/24", Ranges: []string{"203.0.113.30-203.0.113.39"}, Exclude: []string{"203.0.113.31"},
		}}}}}
	lbs := []string{"198.51.100.70-198.51.100.79", "192.0.2.32/27"}
	for cidr, conflict := range map[string]bool{
		"203.0.113.5/32": true, "203.0.113.31/32": false, "203.0.113.32/30": true,
		"198.51.100.0/24": true, "198.51.100.79/32": true, "198.51.100.80/32": false, "192.0.2.40/32": true,
	} {
		if got := publicConflict(netip.MustParsePrefix(cidr), peers, lbs, nil); (got != "") != conflict {
			t.Errorf("%s: conflict %q, want present = %t", cidr, got, conflict)
		}
	}
}

func TestPeerFenceInstallerIngress(t *testing.T) {
	installer := map[string]any{"ingress": "192.0.2.10", "sandboxIngress": "192.0.2.20"}
	check := func(lastOctet string, protected bool) {
		t.Helper()
		ip := "192.0.2." + lastOctet
		if got := publicConflict(netip.MustParsePrefix(ip+"/32"), nil, nil, appendInstallerIngress(nil, installer)); (got != "") != protected {
			t.Errorf("%s: conflict %q, want present = %t", ip, got, protected)
		}
	}
	check("10", true)
	check("20", true)
	check("40", false)
	installer["ingressAddresses"] = []any{"192.0.2.10", "ignored", "192.0.2.40"}
	check("10", true)
	check("20", true)
	check("40", true)
	check("41", false)
}

func TestPeerFenceAPIAddresses(t *testing.T) {
	// No cluster connection: configured API addresses are known independently of the node inventory.
	all := []externalservice.ExternalService{{ID: "east", Config: map[string]any{"network": map[string]any{"cidrPool": "10.11.0.0/16"}}},
		{ID: "west", Config: map[string]any{"apiUrl": "https://192.0.2.10:8006", "apiUrls": []any{"https://192.0.2.20:8006"}}}}
	if got := readPeerNodes(t.Context(), all, nil)["west"]; got == nil || got.complete || !slices.Equal(got.cidrs, []string{"192.0.2.10/32", "192.0.2.20/32"}) {
		t.Fatalf("API addresses without a node read: %+v", got)
	}
}
