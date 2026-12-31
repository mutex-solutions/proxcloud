package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/pvetest"
)

// Proxmox keeps the alias of every name, and the name comes back out of it. A plain name's alias is what it always was.
func TestVnetAliasSurvivesProxmox(t *testing.T) {
	const project = "6a46b1464d44db697643c5f7"
	for _, name := range []string{"web", "web net (1) [a/b]", "mạng", "Café", "网络", "R&D", "bob's", `a"#!%$~{}|\b`, "web ", ":x", "🚀 rocket",
		strings.Repeat("a", 228), strings.Repeat("🚀", 42), strings.Repeat("&", 170)} {
		alias := VnetAlias(project, name)
		stored, ok := pvetest.VnetAlias(alias)
		if !ok || stored != alias {
			t.Errorf("%q: Proxmox took %v and kept %q of %q", name, ok, stored, alias)
		}
		owner, kept, owned := aliasProject(stored)
		if !owned || owner != project || vnetName(kept) != name || !ValidNetworkName(project, name) {
			t.Errorf("%q: read back as %q of %q", name, vnetName(kept), owner)
		}
	}
	if got := VnetAlias(project, "web net"); got != OwnershipAlias(project, "web net") {
		t.Errorf("a plain name is stored as %q", got)
	}
	for _, name := range []string{strings.Repeat("a", 229), strings.Repeat("ạ", 57)} {
		if ValidNetworkName(project, name) {
			t.Errorf("%d bytes pass as a name that fits", len(name))
		}
		if stored, ok := pvetest.VnetAlias(VnetAlias(project, name)); !ok || stored == "" {
			t.Errorf("%d bytes: a cut name lost its owner too", len(name))
		}
	}
}

// Only a vnet without any alias that the row names, by id, zone and subnet, is the project's to take back.
func TestLostNetworkOwners(t *testing.T) {
	row := func(id, zone string, cidrs ...any) cloud.CloudResource {
		return cloud.CloudResource{ProjectID: "p1", Type: cloud.TypeNetwork, ExternalID: id, Data: NetworkData(id, "mạng", zone, map[string]any{"subnets": cidrs})}
	}
	want := VnetAlias("p1", "mạng")
	for name, c := range map[string]struct {
		vnet string
		row  cloud.CloudResource
		lost bool
	}{
		"lost":                                {`{"vnet":"v1","zone":"z"}`, row("v1", "z", "10.100.0.0/24"), true},
		"lost, its row lists no subnet":       {`{"vnet":"v1","zone":"z"}`, row("v1", "z"), true},
		"written back and not applied":        {`{"vnet":"v1","zone":"z","state":"changed","pending":{"alias":"` + want + `"}}`, row("v1", "z", "10.100.0.0/24"), true},
		"somebody's alias waits for an apply": {`{"vnet":"v1","zone":"z","state":"changed","pending":{"alias":"ops"}}`, row("v1", "z", "10.100.0.0/24"), false},
		"another vnet":                        {`{"vnet":"v2","zone":"z"}`, row("v1", "z", "10.100.0.0/24"), false},
		"another zone":                        {`{"vnet":"v1","zone":"y"}`, row("v1", "z", "10.100.0.0/24"), false},
		"other subnets":                       {`{"vnet":"v1","zone":"z"}`, row("v1", "z", "10.100.9.0/24"), false},
		"an operator's alias":                 {`{"vnet":"v1","zone":"z","alias":"ops"}`, row("v1", "z", "10.100.0.0/24"), false},
		"another project's":                   {`{"vnet":"v1","zone":"z","alias":"st:p2:web"}`, row("v1", "z", "10.100.0.0/24"), false},
		"its own":                             {`{"vnet":"v1","zone":"z","alias":"st:p1:web"}`, row("v1", "z", "10.100.0.0/24"), false},
		"being deleted":                       {`{"vnet":"v1","zone":"z","state":"deleted"}`, row("v1", "z", "10.100.0.0/24"), false},
	} {
		_, client := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/cluster/sdn/vnets":            func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"data":[%s]}`, c.vnet) },
			"GET /api2/json/cluster/sdn/vnets/v1/subnets": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"cidr":"10.100.0.0/24"}]}`) },
		})
		got, err := (&Service{C: client}).LostNetworkOwners(context.Background(), "p1", []cloud.CloudResource{c.row})
		if err != nil || (got["v1"] == want) != c.lost || !c.lost && len(got) != 0 {
			t.Errorf("%s: %v %v", name, got, err)
		}
		if got, err := (&Service{C: client}).LostNetworkOwners(context.Background(), "p2", []cloud.CloudResource{c.row}); err != nil || len(got) != 0 {
			t.Errorf("%s: another project gets %v %v", name, got, err)
		}
	}
}

// Proxmox takes 512 characters in a rule's source and dest: longer lists become several rules that match the same.
func TestIsolationOfMoreSubnetsThanARuleHolds(t *testing.T) {
	ctx := context.Background()
	const pool = "10.100.0.0/16"
	var subnets []map[string]string
	extra := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/vnets/vaaa11/subnets": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": subnets})
		},
		"GET /api2/json/cluster/firewall/options": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":{"enable":1}}`) },
	}
	for i := range 70 {
		subnets = append(subnets, map[string]string{"cidr": fmt.Sprintf("10.100.%d.0/24", 100+i)})
	}
	var blocked, sandbox []string
	for i := range 60 {
		blocked = append(blocked, fmt.Sprintf("198.51.100.%d/32", 100+i))
		sandbox = append(sandbox, fmt.Sprintf("10.110.%d.0/24", 100+i))
	}
	s, rules, writes := isolationFakeNodes(t, nil, extra)
	if err := s.ReconcileIsolation(ctx, "p1", pool, blocked, sandbox); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckIsolation(ctx, pool, blocked, sandbox); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ src, dst, want string }{
		{"10.100.100.10", "10.100.169.10", "allow"}, {"10.100.169.10", "10.100.100.10", "allow"}, {"10.100.130.10", "10.100.0.10", "allow"},
		{"10.100.100.10", "10.100.200.10", "drop"}, {"10.100.200.10", "10.100.169.10", "drop"},
		{"10.100.100.10", "198.51.100.159", "drop"}, {"10.100.169.10", "192.0.2.11", "drop"}, {"10.100.100.10", "10.110.159.10", "drop"},
		{"10.110.159.10", "198.51.100.159", "drop"}, {"10.110.100.10", "10.100.100.10", "drop"}, {"10.100.100.10", "1.1.1.1", "pass"},
	} {
		if got := hostChain(*rules, "forward", packet{"", c.src, c.dst, "tcp", 22}); got != c.want {
			t.Errorf("%s to %s: %s, want %s", c.src, c.dst, got, c.want)
		}
	}
	n := *writes
	if err := s.ReconcileIsolation(ctx, "p1", pool, blocked, sandbox); err != nil || *writes != n {
		t.Fatalf("a second reconcile: %v, %d writes", err, *writes-n)
	}

	// The cut points move when the config gets or loses the installation's own range: still its difference alone.
	const own = "10.109.0.0/24"
	for _, with := range [][]string{append(slices.Clone(sandbox), own), sandbox} {
		if ok, err := s.IsolationDiffersOnlyIn(ctx, []string{own}, pool, blocked, with); err != nil || !ok {
			t.Fatalf("%d sandbox networks in the config: %v %v", len(with), ok, err)
		}
		if err := s.WriteProviderIsolation(ctx, pool, blocked, append(slices.Clone(sandbox), own)); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := s.IsolationDiffersOnlyIn(ctx, []string{own}, pool, blocked[1:], sandbox); ok {
		t.Fatal("a blocked network left out passed as a difference of the own range")
	}

	// One subnet less: no rule names it any more.
	subnets = subnets[1:]
	if err := s.ReconcileIsolation(ctx, "p1", pool, blocked, sandbox); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(*rules, func(r FirewallRule) bool { return strings.Contains(r.Source+","+r.Dest, "10.100.100.0/24") }) {
		t.Fatal("a rule still names the removed subnet")
	}
}
