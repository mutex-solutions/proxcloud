package admin

import (
	"encoding/json"
	"net/netip"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestPGPeerFenceGolden(t *testing.T) {
	h := &Handler{repo: NewRepo(templateUpdatesDB(t))}
	all := []externalservice.ExternalService{
		{ID: "east", Name: "East", Config: map[string]any{"network": map[string]any{
			"cidrPool": "10.11.0.0/16",
		}}},
		{ID: "west", Name: "West", Config: map[string]any{
			"network":          map[string]any{"cidrPool": "10.12.0.0/16"},
			"installerNetwork": map[string]any{"sandboxIngress": "198.51.100.42"},
		}},
	}
	live := &peerRead{nodes: map[string]*peerNodes{
		"east": {cidrs: []string{"192.0.2.0/24", "192.0.2.3/32"}, complete: true},
		"west": {cidrs: []string{"198.51.100.0/24", "198.51.100.9/32", "203.0.113.9/32"}},
	}, ingress: []netip.Addr{netip.MustParseAddr("192.0.2.42")}}
	plans, err := h.peerFences(t.Context(), all, live)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(plans)
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"serviceId":"east","proposed":["10.12.0.0/16","198.51.100.9/32","203.0.113.9/32"],"unfenced":["10.12.0.0/16","198.51.100.9/32","203.0.113.9/32"],"warnings":["Could not read all node or API addresses of \"West\". Check the connection before replacing any rules.","Left out 198.51.100.0/24 of \"West\" on \"East\": it overlaps public service ingress 198.51.100.42."]},{"serviceId":"west","proposed":["10.11.0.0/16","192.0.2.3/32"],"unfenced":["10.11.0.0/16","192.0.2.3/32"],"warnings":["Left out 192.0.2.0/24 of \"East\" on \"West\": it overlaps public service ingress 192.0.2.42."]}]`
	if string(got) != want {
		t.Fatalf("peer fence JSON:\ngot  %s\nwant %s", got, want)
	}
}
