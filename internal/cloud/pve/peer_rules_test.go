package pve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const (
	peerPool = "10.100.0.0/16"
	peerOwn  = "10.100.0.0/24,10.100.1.0/24" // both networks of p1 in isolationFake
	peerBoth = "10.100.1.0/24,10.100.5.0/24" // vaaa11 of p1 with vccc33 of p2
)

// peerCluster is isolationFake with a zone, gateways and networks that a test can change.
type peerCluster struct {
	*Service
	rules    *[]FirewallRule
	vnets    []SDNVnet
	zone     SDNZone
	subnets  map[string][]SDNSubnet
	nodes    string
	grants   []PeerGrant
	hookErr  error
	asked    int
	requests []string // every request: method, path, body
	onWrite  func()
	answers  map[string]string // bodies of reads by path, in place of the cluster's
}

func newPeerCluster(t *testing.T, rules []FirewallRule) *peerCluster {
	t.Helper()
	sub := func(cidr string) []SDNSubnet {
		return []SDNSubnet{{CIDR: cidr, Gateway: strings.Replace(cidr, ".0/24", ".1", 1)}}
	}
	p := &peerCluster{zone: SDNZone{Zone: "overlay", Type: "evpn", ExitNodes: "pve1"}, nodes: `{"data":[{"node":"pve1","status":"online"}]}`,
		vnets: []SDNVnet{{Vnet: "vaaa11", Zone: "overlay", Alias: "st:p1:web"}, {Vnet: "vbbb22", Zone: "overlay", Alias: "st:p1:db"},
			{Vnet: "vccc33", Zone: "overlay", Alias: "st:p2:other"}, {Vnet: "vddd44", Zone: "overlay", Alias: "st:p3:third"}},
		subnets: map[string][]SDNSubnet{"vaaa11": sub("10.100.1.0/24"), "vbbb22": sub("10.100.0.0/24"), "vccc33": sub("10.100.5.0/24"), "vddd44": sub("10.100.7.0/24")}}
	answer := func(v func() any) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": v()})
		}
	}
	extra := fakeRoutes{
		"GET /api2/json/cluster/sdn/vnets": answer(func() any { return p.vnets }),
		"GET /api2/json/cluster/sdn/zones": answer(func() any { return []SDNZone{p.zone} }),
		"GET /api2/json/nodes":             func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, p.nodes) },
	}
	for vnet := range p.subnets {
		extra["GET /api2/json/cluster/sdn/vnets/"+vnet+"/subnets"] = func(w http.ResponseWriter, r *http.Request) {
			if p.subnets[vnet] == nil {
				refuse(w, r)
				return
			}
			answer(func() any { return p.subnets[vnet] })(w, r)
		}
	}
	p.Service, p.rules, _ = isolationFakeNodes(t, rules, extra)
	p.C.http.Transport = peerRecorder{cmp.Or(p.C.http.Transport, http.DefaultTransport), p}
	p.Peers = func(_ context.Context, project string) ([]PeerGrant, error) {
		p.asked++
		if project != "p1" {
			return nil, p.hookErr
		}
		return p.grants, p.hookErr
	}
	return p
}

type peerRecorder struct {
	http.RoundTripper
	p *peerCluster
}

func (r peerRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	if req.GetBody != nil {
		b, _ := req.GetBody()
		raw, _ := io.ReadAll(b)
		body = string(raw)
	}
	r.p.requests = append(r.p.requests, req.Method+" "+req.URL.RequestURI()+" "+body)
	if body, ok := r.p.answers[req.URL.Path]; ok && req.Method == http.MethodGet {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	resp, err := r.RoundTripper.RoundTrip(req)
	if req.Method != http.MethodGet && r.p.onWrite != nil {
		r.p.onWrite()
	}
	return resp, err
}

func (p *peerCluster) writes() []string {
	return slices.DeleteFunc(slices.Clone(p.requests), func(r string) bool { return strings.HasPrefix(r, "GET ") })
}

func (p *peerCluster) reconcile(t *testing.T) {
	t.Helper()
	if err := p.ReconcileIsolation(t.Context(), "p1", peerPool, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// peerAccepts are the enabled ACCEPTs that join two projects.
func (p *peerCluster) peerAccepts() (out []string) {
	for _, r := range *p.rules {
		if r.Type == "forward" && r.Action == "ACCEPT" && r.Source != peerOwn {
			out = append(out, fmt.Sprintf("%s>%s %d %s", r.Source, r.Dest, r.Enable, r.Comment))
		}
	}
	slices.Sort(out)
	return out
}

func peerGrant(id, vnet, project, cidr string) PeerGrant {
	return PeerGrant{ID: id, Zone: "overlay", Here: []PeerEnd{{"p1", "vaaa11", []string{"10.100.1.0/24"}}, {project, vnet, []string{cidr}}}}
}

func accept(list string) string { return list + ">" + list + " 1 " + isolationComment + ":p1" }

// A site without a peering gets the requests it always got, in the same order, reads included.
func TestPeerRulesChangeNothingWithoutAPeering(t *testing.T) {
	run := func(hook bool) []string {
		p := newPeerCluster(t, blanketGateway("p1", "10.100.1.0/24,10.100.9.0/24"))
		if !hook {
			p.Peers = nil
		}
		p.reconcile(t)
		p.reconcile(t)
		if _, err := p.TeardownProjectNetworks(t.Context(), "p9"); err != nil {
			t.Fatal(err)
		}
		if hook && p.asked != 2 {
			t.Errorf("the hook was asked %d times, want once for each reconcile and not at a teardown", p.asked)
		}
		return p.requests
	}
	if without, with := run(false), run(true); !slices.Equal(without, with) || len(without) < 10 {
		t.Fatalf("without a hook:\n%s\nwith a hook and no peering:\n%s", strings.Join(without, "\n"), strings.Join(with, "\n"))
	}
}

func TestPeerRules(t *testing.T) {
	p := newPeerCluster(t, nil)
	p.grants = []PeerGrant{peerGrant("x1", "vccc33", "p2", "10.100.5.0/24")}
	p.reconcile(t)
	if got := p.peerAccepts(); !slices.Equal(got, []string{accept(peerBoth)}) {
		t.Fatalf("one peering: %v", got)
	}
	forward := func(from, to, want string) {
		t.Helper()
		if got := hostChain(*p.rules, "forward", packet{"", from, to, "tcp", 443}); got != want {
			t.Errorf("%s to %s: %s, want %s\n%+v", from, to, got, want, *p.rules)
		}
	}
	forward("10.100.1.9", "10.100.5.9", "allow")
	forward("10.100.5.9", "10.100.1.9", "allow")
	forward("10.100.0.9", "10.100.5.9", "drop") // the other network of p1 is not in it
	if got := hostChain(*p.rules, "in", packet{"", "10.100.5.9", "10.100.1.1", "udp", 53}); got != "drop" {
		t.Errorf("a peer reaches the node's gateway: %s", got)
	}

	// The provider-wide rules change: the rule is above the new DROPs again.
	if err := p.ReconcileIsolation(t.Context(), "p2", peerPool, []string{"198.51.100.0/24"}, nil); err != nil {
		t.Fatal(err)
	}
	forward("10.100.1.9", "10.100.5.9", "allow")
	if got := p.peerAccepts(); len(got) != 2 || !slices.Contains(got, accept(peerBoth)) { // and p2's own
		t.Fatalf("after a rebuild: %v", got)
	}
	*p.rules = slices.DeleteFunc(*p.rules, func(r FirewallRule) bool { return r.Comment == isolationComment+":p2" })

	// A second one has a rule of its own, and joins nobody else.
	p.grants = append(p.grants, peerGrant("x2", "vddd44", "p3", "10.100.7.0/24"))
	if err := p.ReconcileIsolation(t.Context(), "p1", peerPool, []string{"198.51.100.0/24"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := p.peerAccepts(); !slices.Equal(got, []string{accept(peerBoth), accept("10.100.1.0/24,10.100.7.0/24")}) {
		t.Fatalf("two peerings: %v", got)
	}
	forward("10.100.5.9", "10.100.7.9", "drop")

	// Up to date: no write. Ended: only that rule goes, and it goes before anything is added.
	p.requests = nil
	p.reconcileBlocked(t)
	if w := p.writes(); len(w) != 0 {
		t.Fatalf("writes on an up-to-date set: %v", w)
	}
	p.grants = p.grants[1:]
	*p.rules = slices.DeleteFunc(*p.rules, func(r FirewallRule) bool { return r.Type == "in" && r.Proto == "icmp" })
	p.reconcileBlocked(t)
	if got := p.peerAccepts(); !slices.Equal(got, []string{accept("10.100.1.0/24,10.100.7.0/24")}) {
		t.Fatalf("one ended: %v", got)
	}
	if w := p.writes(); len(w) != 2 || !strings.HasPrefix(w[0], "DELETE ") || !strings.HasPrefix(w[1], "POST ") {
		t.Fatalf("the rule of the ended peering did not go first: %v", w)
	}
}

func (p *peerCluster) reconcileBlocked(t *testing.T) {
	t.Helper()
	if err := p.ReconcileIsolation(t.Context(), "p1", peerPool, []string{"198.51.100.0/24"}, nil); err != nil {
		t.Fatal(err)
	}
}

// A rule exists only as long as the live cluster is what was agreed, and an old one goes at the next pass.
func TestPeerRulesFollowTheLiveCluster(t *testing.T) {
	remote := PeerGrant{ID: "x1", Zone: "overlay", Gateway: "pve1", Remote: []string{"10.130.3.0/24"}, Here: []PeerEnd{{"p1", "vaaa11", []string{"10.100.1.0/24"}}}}
	local := peerGrant("x1", "vccc33", "p2", "10.100.5.0/24")
	simple := func(p *peerCluster) { p.zone = SDNZone{Zone: "overlay", Type: "simple"} }
	twoNodes := func(p *peerCluster) {
		simple(p)
		p.nodes = `{"data":[{"node":"pve1","status":"online"},{"node":"pve2","status":"offline"}]}`
	}
	closedNode := func(p *peerCluster) {
		twoNodes(p)
		p.C.closedNodes = func(context.Context) ([]string, error) { return []string{"pve2"}, nil }
	}
	vrf := func(p *peerCluster) { simple(p); p.zone.DedicatedVRF = 1 }
	for _, tc := range []struct {
		name   string
		grant  PeerGrant
		change func(p *peerCluster)
		keeps  bool
	}{
		{"other ranges", local, func(p *peerCluster) {
			p.subnets["vccc33"] = append(p.subnets["vccc33"], SDNSubnet{CIDR: "10.100.6.0/24", Gateway: "10.100.6.1"})
		}, false},
		{"other owner", local, func(p *peerCluster) { p.vnets[2].Alias = "st:p4:other" }, false},
		{"network gone", local, func(p *peerCluster) { p.vnets = p.vnets[:2] }, false},
		{"other zone", local, func(p *peerCluster) { p.vnets[2].Zone, p.zone.Zone = "z2", "z2" }, false},
		{"provider has another zone", local, func(p *peerCluster) { p.grants[0].Zone = "z2" }, false},
		{"SNAT staged", local, func(p *peerCluster) { p.subnets["vccc33"][0].Pending = map[string]int{"snat": 1} }, true},
		{"second exit node, one location", local, func(p *peerCluster) { p.zone.ExitNodes = "pve1,pve2" }, true},
		{"second exit node", remote, func(p *peerCluster) { p.zone.ExitNodes = "pve1,pve2" }, false},
		{"another exit node", remote, func(p *peerCluster) { p.zone.ExitNodes = "pve2" }, false},
		{"simple zone", remote, simple, true},
		{"simple zone, two nodes", remote, twoNodes, false},
		{"simple zone, second node closed for servers", remote, closedNode, false},
		{"simple zone, VRF", remote, vrf, false},
		{"simple zone, one location", local, simple, true},
		{"simple zone, two nodes, one location", local, twoNodes, false},
		{"simple zone, second node closed for servers, one location", local, closedNode, false},
		{"simple zone, VRF, one location", local, vrf, false},
		{"simple zone, VRF staged, one location", local, func(p *peerCluster) {
			simple(p)
			p.zone.State, p.zone.Pending = "changed", map[string]int{"dedicated-vrf": 1}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPeerCluster(t, nil)
			p.grants = []PeerGrant{tc.grant}
			p.reconcile(t)
			rule := p.peerAccepts()
			if len(rule) != 1 {
				t.Fatalf("no rule to begin with: %v", rule)
			}
			tc.change(p)
			p.reconcile(t)
			if got := p.peerAccepts(); tc.keeps && !slices.Equal(got, rule) || !tc.keeps && len(got) != 0 {
				t.Fatalf("rules %v, want kept %v", got, tc.keeps)
			}
		})
	}
}

// What cannot be read or is not a valid grant changes nothing at all: neither the peering's rule nor the project's own.
func TestPeerRulesErrorWritesNothing(t *testing.T) {
	local := peerGrant("x1", "vccc33", "p2", "10.100.5.0/24")
	bad := func(cidr string) func(*peerCluster) {
		return func(p *peerCluster) { p.grants = []PeerGrant{local, peerGrant("x2", "vddd44", "p3", cidr)} }
	}
	for name, change := range map[string]func(*peerCluster){
		"hook":        func(p *peerCluster) { p.hookErr = errors.New("database is away") },
		"read":        func(p *peerCluster) { p.subnets["vccc33"] = nil },
		"nodes":       func(p *peerCluster) { p.zone.Type, p.nodes = "simple", "not json" },
		"nodes null":  func(p *peerCluster) { p.zone.Type, p.nodes = "simple", `{"data":null}` },
		"nodes empty": func(p *peerCluster) { p.zone.Type, p.nodes = "simple", `{"data":[]}` },
		"nodes blank": func(p *peerCluster) { p.zone.Type, p.nodes = "simple", `{"data":[{"status":"online"}]}` },
		"not a range": bad("10.100.7.0"),
		"host bits":   bad("10.100.7.1/24"),
		"default":     bad("0.0.0.0/0"),
		"IPv6":        bad("2001:db8::/64"),
		"no range":    func(p *peerCluster) { p.grants = []PeerGrant{{ID: "x2", Zone: "overlay", Here: local.Here[:1]}} },
		"empty end": func(p *peerCluster) {
			p.grants = []PeerGrant{{ID: "x2", Zone: "overlay", Here: []PeerEnd{local.Here[0], {ProjectID: "p2", VNet: "vccc33"}}}}
		},
		"no gateway": func(p *peerCluster) {
			p.grants = []PeerGrant{{ID: "x2", Zone: "overlay", Here: local.Here[:1], Remote: []string{"10.130.3.0/24"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPeerCluster(t, nil)
			p.grants = []PeerGrant{local}
			if strings.HasPrefix(name, "nodes") {
				p.grants = []PeerGrant{{ID: "x1", Zone: "overlay", Gateway: "pve1", Here: local.Here[:1], Remote: []string{"10.130.3.0/24"}}}
			}
			p.reconcile(t)
			*p.rules = slices.DeleteFunc(*p.rules, func(r FirewallRule) bool { return r.Proto == "icmp" }) // so that a pass has something to write
			p.requests = nil
			change(p)
			if err := p.ReconcileIsolation(t.Context(), "p1", peerPool, nil, nil); err == nil {
				t.Error("no error")
			}
			if w := p.writes(); len(w) != 0 {
				t.Errorf("writes: %v", w)
			}
		})
	}
}

// A rebuild of the provider-wide rules puts the projects' rules back before anybody asks for the peerings: a disabled
// one must not come back enabled when that question fails.
func TestPeerRuleDisabledStaysOffInARebuild(t *testing.T) {
	p := newPeerCluster(t, nil)
	p.grants = []PeerGrant{peerGrant("x1", "vccc33", "p2", "10.100.5.0/24")}
	p.reconcile(t)
	for i := range *p.rules {
		if (*p.rules)[i].Source == peerBoth {
			(*p.rules)[i].Enable = 0
		}
	}
	p.hookErr = errors.New("database is away")
	p.onWrite = func() {
		if slices.Contains(p.peerAccepts(), accept(peerBoth)) {
			t.Error("the disabled rule was switched on")
		}
	}
	blocked := []string{"198.51.100.0/24"}
	if err := p.ReconcileIsolation(t.Context(), "p1", peerPool, blocked, nil); err == nil {
		t.Fatal("no error")
	}
	if !slices.ContainsFunc(*p.rules, func(r FirewallRule) bool { return r.Action == "DROP" && strings.Contains(r.Dest, blocked[0]) }) {
		t.Fatal("the provider-wide rules were not rebuilt")
	}
	p.hookErr, p.onWrite = nil, nil
	p.reconcileBlocked(t)
	if got := p.peerAccepts(); !slices.Equal(got, []string{accept(peerBoth)}) {
		t.Fatalf("after a pass that could ask: %v", got)
	}
}

// A rebuild that stopped before it moved the ACCEPTs leaves them below the new DROPs, where they have no effect.
func TestPeerRuleBelowTheDropsIsPutOnTop(t *testing.T) {
	p := newPeerCluster(t, nil)
	p.grants = []PeerGrant{peerGrant("x1", "vccc33", "p2", "10.100.5.0/24")}
	p.reconcile(t)
	want := slices.Clone(*p.rules)
	isDrop := func(r FirewallRule) bool { return r.Comment == isolationComment }
	drops := slices.DeleteFunc(slices.Clone(want), func(r FirewallRule) bool { return !isDrop(r) })
	*p.rules = append(drops, slices.DeleteFunc(slices.Clone(want), isDrop)...)
	for i := range *p.rules {
		(*p.rules)[i].Pos = i
	}
	check := func(want string) {
		t.Helper()
		for _, way := range [][2]string{{"10.100.1.9", "10.100.5.9"}, {"10.100.5.9", "10.100.1.9"}, {"10.100.1.9", "10.100.0.9"}} {
			if got := hostChain(*p.rules, "forward", packet{"", way[0], way[1], "tcp", 443}); got != want {
				t.Errorf("%s to %s: %s, want %s", way[0], way[1], got, want)
			}
		}
	}
	check("drop")
	p.reconcile(t)
	check("allow")
	if len(*p.rules) != len(want) {
		t.Errorf("%d rules, want %d: %+v", len(*p.rules), len(want), *p.rules)
	}
	p.requests = nil
	p.reconcile(t)
	if w := p.writes(); len(w) != 0 {
		t.Errorf("writes on an up-to-date set: %v", w)
	}
}

// A rebuild that stopped with the new DROPs in and the old ones still there runs again at the next pass. What its DROPs
// closed stays closed in every step of that one, until the peering has been asked for and checked.
func TestPeerRuleStaysClosedInARepeatedRebuild(t *testing.T) {
	for name, fail := range map[string]func(*peerCluster){
		"hook": func(p *peerCluster) { p.hookErr = errors.New("database is away") },
		"read": func(p *peerCluster) { p.subnets["vccc33"] = nil },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPeerCluster(t, nil)
			p.grants = []PeerGrant{peerGrant("x1", "vccc33", "p2", "10.100.5.0/24")}
			p.reconcile(t)
			subnets := p.subnets["vccc33"]
			verdict := func(from, to string) string {
				return hostChain(*p.rules, "forward", packet{"", from, to, "tcp", 443})
			}
			if got := verdict("10.100.1.9", "10.100.5.9"); got != "allow" {
				t.Fatalf("to begin with: %s", got)
			}
			blocked := []string{"198.51.100.0/24"}
			want, _, _, _, _, err := p.isolationWant(t.Context(), peerPool, blocked, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			*p.rules = append(want, *p.rules...)
			for i := range *p.rules {
				(*p.rules)[i].Pos = i
			}
			fail(p)
			p.onWrite = func() {
				if got := verdict("10.100.1.9", "10.100.5.9"); got != "drop" {
					t.Errorf("the peering is open before it was checked: %s", got)
				}
			}
			p.requests = nil
			if err := p.ReconcileIsolation(t.Context(), "p1", peerPool, blocked, nil); err == nil {
				t.Fatal("no error")
			}
			if len(p.writes()) == 0 {
				t.Fatal("the rebuild did not run again")
			}
			p.hookErr, p.onWrite, p.subnets["vccc33"] = nil, nil, subnets
			p.reconcileBlocked(t)
			for _, to := range []string{"10.100.5.9", "10.100.0.9"} {
				if got := verdict("10.100.1.9", to); got != "allow" {
					t.Errorf("to %s after a pass that could ask: %s", to, got)
				}
			}
			p.requests = nil
			p.reconcileBlocked(t)
			if w := p.writes(); len(w) != 0 {
				t.Errorf("writes on an up-to-date set: %v", w)
			}
		})
	}
}

// A former pool's network has its ACCEPT below the DROPs of the present pool, which do not touch it. When the pool is
// widened over it, the rule moves above the new DROPs in the same rebuild.
func TestRebuildMovesAnAcceptNoDropShadowed(t *testing.T) {
	old := isolationRules("10.100.0.0/16", nil, nil, isolationComment)
	s, rules, _ := isolationFakeNodes(t, append(old, projectIsolationRules("p9", []string{"10.101.3.0/24"})...), nil)
	if err := s.ReconcileIsolation(t.Context(), "p1", "10.100.0.0/15", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := hostChain(*rules, "forward", packet{"", "10.101.3.9", "10.101.3.10", "tcp", 443}); got != "allow" {
		t.Fatalf("the project's own traffic: %s\n%+v", got, *rules)
	}
}

// An answer without a list ends a pass with an error and no write; an empty list is a project without networks or a
// cluster without rules.
func TestIsolationPassNeedsItsLists(t *testing.T) {
	for _, body := range []string{`{"data":null}`, `{}`, `{"data":[]}`} {
		empty := strings.Contains(body, "[")
		for _, list := range []string{"sdn/vnets", "sdn/vnets/vaaa11/subnets", "firewall/rules"} {
			t.Run(list+" "+body, func(t *testing.T) {
				p := newPeerCluster(t, nil)
				p.grants = []PeerGrant{peerGrant("x1", "vccc33", "p2", "10.100.5.0/24")}
				p.reconcile(t)
				before := slices.Clone(*p.rules)
				p.grants, p.requests = nil, nil // ended: the next pass has a rule to remove
				p.answers = map[string]string{"/api2/json/cluster/" + list: body}
				err := p.ReconcileIsolation(t.Context(), "p1", peerPool, nil, nil)
				if (err == nil) != empty {
					t.Fatalf("error %v", err)
				}
				if !empty && (len(p.writes()) != 0 || !slices.Equal(*p.rules, before)) {
					t.Fatalf("writes: %v", p.writes())
				}
				if empty && list == "sdn/vnets" && slices.ContainsFunc(*p.rules, isProjectIsolationRule) {
					t.Fatalf("rules of a project without networks: %+v", *p.rules)
				}
			})
		}
	}
	// The list goes missing after the provider-wide rules were checked: the revoked rule does not count as gone.
	p := newPeerCluster(t, nil)
	p.grants = []PeerGrant{peerGrant("x1", "vccc33", "p2", "10.100.5.0/24")}
	p.reconcile(t)
	p.answers = map[string]string{"/api2/json/cluster/firewall/rules": `{"data":null}`}
	p.requests = nil
	if err := p.setProjectIsolation(t.Context(), "p1", peerPool, strings.Split(peerOwn, ",")); err == nil || len(p.writes()) != 0 {
		t.Fatalf("error %v, writes %v", err, p.writes())
	}
}

// An answer without a list says nothing about the rules: neither that none joins the networks nor that none is left.
func TestPeerRulesNeedARuleList(t *testing.T) {
	a, b := []string{"10.100.1.0/24"}, []string{"10.100.5.0/24"}
	for body, bad := range map[string]bool{`{"data":null}`: true, `{}`: true, `{"data":[]}`: false} {
		s, _, _ := isolationFakeNodes(t, nil, fakeRoutes{"GET /api2/json/cluster/firewall/rules": say(body)})
		if got, err := s.Joined(t.Context(), a, b); got || (err != nil) != bad {
			t.Errorf("%s: Joined = %v, %v", body, got, err)
		}
		if err := s.ClearEnded(t.Context(), "x1"); (err != nil) != bad {
			t.Errorf("%s: ClearEnded = %v", body, err)
		}
	}
}

func TestClearEndedNeedsTheListOfEachDelete(t *testing.T) {
	reads := 0
	s, _, _ := isolationFakeNodes(t, nil, fakeRoutes{"GET /api2/json/cluster/firewall/rules": func(w http.ResponseWriter, _ *http.Request) {
		if reads++; reads == 1 {
			fmt.Fprint(w, `{"data":[{"pos":0,"type":"forward","action":"DROP","comment":"proxcloud:peering-ended:x1"}]}`)
			return
		}
		fmt.Fprint(w, `{"data":null}`)
	}})
	if err := s.ClearEnded(t.Context(), "x1"); err == nil {
		t.Fatal("the marker counts as removed")
	}
}

func TestPeerRulesEndWithTheProjectsNetworks(t *testing.T) {
	p := newPeerCluster(t, nil)
	p.grants = []PeerGrant{peerGrant("x1", "vccc33", "p2", "10.100.5.0/24")}
	p.reconcile(t)
	asked := p.asked
	if err := p.setProjectIsolation(t.Context(), "p1", "", nil); err != nil { // the last step of a teardown
		t.Fatal(err)
	}
	if got := p.peerAccepts(); len(got) != 0 || p.asked != asked {
		t.Fatalf("rules %v, hook asked %d times more", got, p.asked-asked)
	}
}

func TestPeerRuleWithManyRanges(t *testing.T) {
	p := newPeerCluster(t, nil)
	var cidrs []string
	for i := range 60 {
		c := fmt.Sprintf("10.100.%d.0/24", 100+i)
		cidrs = append(cidrs, c)
		p.subnets["vccc33"] = append(p.subnets["vccc33"][:i], SDNSubnet{CIDR: c, Gateway: fmt.Sprintf("10.100.%d.1", 100+i)})
	}
	p.grants = []PeerGrant{peerGrant("x1", "vccc33", "p2", "")}
	p.grants[0].Here[1].CIDRs = cidrs
	p.reconcile(t)
	for _, c := range cidrs {
		to := strings.Replace(c, ".0/24", ".9", 1)
		if got := hostChain(*p.rules, "forward", packet{"", "10.100.1.9", to, "tcp", 443}); got != "allow" {
			t.Fatalf("to %s: %s", to, got)
		}
	}
	ctx := t.Context()
	if err := p.MarkEnded(ctx, "x1", []string{"10.100.1.0/24"}, cidrs); err != nil {
		t.Fatal(err)
	}
	marks := func() (n int) {
		for _, r := range *p.rules {
			if r.Comment == peerEndedComment+"x1" {
				n += strings.Count(r.Dest, ",") + 1
			}
		}
		return n
	}
	if marks() != len(cidrs) {
		t.Fatalf("the marker names %d ranges, want %d", marks(), len(cidrs))
	}
	p.requests = nil
	if err := p.MarkEnded(ctx, "x1", []string{"10.100.1.0/24"}, cidrs); err != nil || len(p.writes()) != 0 {
		t.Fatalf("marked again: %v %v", p.writes(), err)
	}
	if err := p.ClearEnded(ctx, "x1"); err != nil || marks() != 0 {
		t.Fatalf("cleared: %d left, %v", marks(), err)
	}
}

func TestPeerEndedMarker(t *testing.T) {
	ctx := t.Context()
	p := newPeerCluster(t, nil)
	p.reconcile(t)
	a, b := []string{"10.100.1.0/24"}, []string{"10.100.5.0/24", "10.100.4.0/24"}
	before := slices.Clone(*p.rules)
	p.requests = nil
	if err := p.MarkEnded(ctx, "x1", a, b); err != nil {
		t.Fatal(err)
	}
	want := FirewallRule{Type: "forward", Action: "DROP", Source: a[0], Dest: "10.100.4.0/24,10.100.5.0/24", Comment: "proxcloud:peering-ended:x1"}
	if w := p.writes(); len(w) != 1 || !strings.Contains(w[0], "enable=0") || !sameLiveRule((*p.rules)[0], want) {
		t.Fatalf("writes %v, rule %+v", w, (*p.rules)[0])
	}
	for _, f := range []FirewallRule{want, before[0]} { // whoever else sends a rule switches it on
		if ruleForm(f).Get("enable") != "1" {
			t.Fatal("ruleForm no longer switches a rule on")
		}
	}
	// It survives a pass over the isolation rules, and the marker of another peering survives its removal.
	if err := p.MarkEnded(ctx, "x10", a, b); err != nil {
		t.Fatal(err)
	}
	p.reconcile(t)
	if err := p.ClearEnded(ctx, "x1"); err != nil {
		t.Fatal(err)
	}
	if got := *p.rules; len(got) != len(before)+1 || got[0].Comment != peerEndedComment+"x10" {
		t.Fatalf("rules %+v", got)
	}
	p.requests = nil
	for _, bad := range [][2][]string{{nil, b}, {a, nil}, {a, {"0.0.0.0/0"}}} {
		if err := p.MarkEnded(ctx, "x2", bad[0], bad[1]); err == nil || len(p.writes()) != 0 {
			t.Errorf("marker for %v: %v, writes %v", bad, err, p.writes())
		}
		if _, err := p.Joined(ctx, bad[0], bad[1]); err == nil {
			t.Errorf("Joined took %v", bad)
		}
	}
}

func TestJoined(t *testing.T) {
	a, b := []string{"10.100.1.0/24"}, []string{"10.100.4.0/24", "10.100.5.0/24"}
	for _, tc := range []struct {
		name string
		rule FirewallRule
		want bool
		err  bool
	}{
		{"peering", FirewallRule{Source: peerBoth, Dest: peerBoth}, true, false},
		{"somebody's", FirewallRule{Source: "10.100.5.7", Dest: "10.100.0.0/16", Comment: "ops", Proto: "tcp", DPort: "22"}, true, false},
		{"address range", FirewallRule{Source: "10.100.0.250-10.100.1.3", Dest: "10.100.4.1"}, true, false},
		{"any to one side", FirewallRule{Dest: "10.100.5.0/24"}, true, false},
		{"one side alone", FirewallRule{Source: peerOwn, Dest: peerOwn}, false, false},
		{"a third network", FirewallRule{Source: "10.100.1.0/24,10.100.7.0/24", Dest: "10.100.1.0/24,10.100.7.0/24"}, false, false},
		{"disabled", FirewallRule{Source: peerBoth, Dest: peerBoth, Enable: -1}, false, false},
		{"DROP", FirewallRule{Source: peerBoth, Dest: peerBoth, Action: "DROP"}, false, false},
		{"IN", FirewallRule{Source: peerBoth, Dest: peerBoth, Type: "in"}, false, false},
		{"IPv6", FirewallRule{Source: "2001:db8::/64", Dest: "2001:db8::1"}, false, false},
		{"IP set", FirewallRule{Source: "+dc/team", Dest: "10.100.1.0/24"}, true, false},
		{"IP set of others", FirewallRule{Source: "+ops", Dest: "10.100.1.0/24"}, false, false},
		{"IP set without the network", FirewallRule{Source: "10.100.1.0/24", Dest: "+dc/butb"}, false, false},
		{"IP set without a part of it", FirewallRule{Source: "10.100.1.0/24", Dest: "+dc/butpart"}, true, false},
		{"empty IP set", FirewallRule{Source: "10.100.1.0/24", Dest: "+dc/empty"}, false, false},
		{"IP set without a list", FirewallRule{Source: "10.100.1.0/24", Dest: "+dc/null"}, false, true},
		{"unreadable IP set", FirewallRule{Source: "+gone", Dest: "10.100.1.0/24"}, false, true},
		{"alias in the other network", FirewallRule{Source: "10.100.1.0/24", Dest: "dc/office"}, true, false},
		{"bare alias in the same network", FirewallRule{Source: "office", Dest: "10.100.5.7"}, false, false},
		{"alias in an IP set", FirewallRule{Source: "+dc/branch", Dest: "10.100.1.0/24"}, true, false},
		{"alias exception", FirewallRule{Source: "+dc/except", Dest: "10.100.1.0/24"}, false, false},
		{"missing alias", FirewallRule{Source: "10.100.1.0/24", Dest: "dc/missing"}, false, true},
		{"invalid alias", FirewallRule{Source: "dc/broken"}, false, true},
		{"unrelated source", FirewallRule{Source: "192.0.2.0/24", Dest: "dc/missing"}, false, false},
		{"unrelated destination", FirewallRule{Source: "dc/missing", Dest: "192.0.2.10"}, false, false},
		{"cluster group", FirewallRule{Type: "group", Action: "peer"}, true, false},
		{"unreadable cluster group", FirewallRule{Type: "group", Action: "unknown"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.rule
			r.Type, r.Action, r.Enable = cmp.Or(r.Type, "forward"), cmp.Or(r.Action, "ACCEPT"), 1+r.Enable
			marker := FirewallRule{Type: "forward", Action: "DROP", Source: a[0], Dest: strings.Join(b, ","), Comment: peerEndedComment + "x"}
			s, _, _ := isolationFakeNodes(t, []FirewallRule{marker, r}, fakeRoutes{
				"GET /api2/json/cluster/firewall/aliases":       say(`{"data":[{"name":"office","cidr":"10.100.5.0/24"},{"name":"broken","cidr":""}]}`),
				"GET /api2/json/cluster/firewall/ipset/branch":  say(`{"data":[{"cidr":"dc/office"}]}`),
				"GET /api2/json/cluster/firewall/ipset/except":  say(`{"data":[{"cidr":"10.100.5.7"},{"cidr":"dc/office","nomatch":1}]}`),
				"GET /api2/json/cluster/firewall/ipset/team":    say(`{"data":[{"cidr":"10.100.1.0/24","nomatch":1},{"cidr":"10.100.5.20"}]}`),
				"GET /api2/json/cluster/firewall/ipset/ops":     say(`{"data":[{"cidr":"10.100.5.0/24","nomatch":1},{"cidr":"192.0.2.0/24"}]}`),
				"GET /api2/json/cluster/firewall/ipset/butb":    say(`{"data":[{"cidr":"10.100.0.0/16"},{"cidr":"10.100.4.0/24","nomatch":1},{"cidr":"10.100.5.0/25","nomatch":1},{"cidr":"10.100.5.128/25","nomatch":1}]}`),
				"GET /api2/json/cluster/firewall/ipset/butpart": say(`{"data":[{"cidr":"10.100.0.0/16"},{"cidr":"10.100.4.0/24","nomatch":1},{"cidr":"10.100.5.0/25","nomatch":1}]}`),
				"GET /api2/json/cluster/firewall/ipset/empty":   say(`{"data":[]}`),
				"GET /api2/json/cluster/firewall/groups/peer":   say(`{"data":[{"type":"forward","action":"ACCEPT","source":"10.100.1.0/24","dest":"10.100.5.0/24","enable":1}]}`),
				"GET /api2/json/cluster/firewall/ipset/null":    say(`{"data":null}`),
			})
			for _, sides := range [][2][]string{{a, b}, {b, a}} {
				if got, err := s.Joined(t.Context(), sides[0], sides[1]); got != tc.want || (err != nil) != tc.err {
					t.Errorf("Joined(%v, %v) = %v, %v", sides[0], sides[1], got, err)
				}
			}
		})
	}
}
