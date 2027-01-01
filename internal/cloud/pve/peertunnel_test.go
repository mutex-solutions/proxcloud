package pve

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// noFabric is what Proxmox says to a token that may read the fabric when there is none.
const noFabric = "fabric 'pcwan' does not exist in configuration"

const (
	keyA = "GgItH+R/ekPfm0Z/0Hg1QD/aBEo9I//gksYk8etky0c="
	keyB = "ZzFDfMz9LQJg7EtR3/ZveyEO8/gQGKmE8QWojfWGETY="
	keyG = "Kay64UG8yvCyLhqU000LxzYeUm0L/hLIl5S8kyKWbdc="
)

var (
	siteA = Tunnel{RemoteID: "site-a", RemotePool: "10.101.0.0/16", RemoteAddress: "203.0.113.20", Port: 51820, RemotePort: 51821, RemoteKey: keyA}
	siteB = Tunnel{RemoteID: "site-b", RemotePool: "10.102.0.0/16", RemoteAddress: "198.51.100.30", Port: 51820, RemotePort: 51820, RemoteKey: keyB}
)

func peering(project, own, remote string) FirewallRule {
	both := own + "," + remote
	return FirewallRule{Type: "forward", Action: "ACCEPT", Source: both, Dest: both, Enable: 1, Comment: isolationComment + ":" + project}
}

// place is where the live rule w stands, -1 for nowhere.
func place(rules []FirewallRule, w FirewallRule) int {
	return slices.IndexFunc(rules, func(r FirewallRule) bool { return sameLiveRule(r, w) })
}

func count(rules []FirewallRule, w FirewallRule) (n int) {
	for _, r := range rules {
		if sameRule(r, w) {
			n++
		}
	}
	return n
}

func TestTunnelRules(t *testing.T) {
	ctx := context.Background()
	pool := FirewallRule{Type: "forward", Action: "DROP", Source: "10.100.0.0/16", Dest: "10.100.0.0/16", Comment: isolationComment, Enable: 1}
	own := projectIsolationRules("p3", []string{"10.100.9.0/24"})[0]
	p1, p2 := peering("p1", "10.100.1.0/24", "10.101.1.0/24"), peering("p2", "10.100.2.0/24", "10.101.2.0/24")
	rights := ""
	srv, rules, writes := isolationFakeNodes(t, []FirewallRule{p1, p2, own, pool}, fabricFake(nil, &rights))
	ensure := func(what string, want int, ts ...Tunnel) {
		t.Helper()
		before := *writes
		if err := srv.EnsureTunnelRules(ctx, ts); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if want >= 0 && *writes-before != want {
			t.Errorf("%s: %d writes, want %d: %+v", what, *writes-before, want, *rules)
		}
		if err := srv.CheckTunnelRules(ctx, ts); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		drop := place(*rules, tunnelRules(siteA)[1])
		for _, a := range []FirewallRule{p1, p2} {
			if i := place(*rules, a); i < 0 || i > drop || i > place(*rules, tunnelRules(siteA)[2]) || count(*rules, a) != 1 {
				t.Errorf("%s: the ACCEPT of %s is at %d, %d copies: %+v", what, a.Comment, i, count(*rules, a), *rules)
			}
		}
		if count(*rules, own) != 1 || count(*rules, pool) != 1 {
			t.Errorf("%s: a rule that is not the tunnel's changed: %+v", what, *rules)
		}
	}

	if err := srv.CheckTunnelRules(ctx, []Tunnel{siteA}); err == nil {
		t.Error("no rule at all passes the check")
	}
	ensure("fresh", 4+2*2, siteA)
	got := slices.DeleteFunc(slices.Clone(*rules), func(r FirewallRule) bool { return r.Comment != "proxcloud:tunnel:site-a" })
	if len(got) != 4 {
		t.Fatalf("rules: %+v", got)
	}
	for _, w := range []FirewallRule{
		{Type: "in", Action: "ACCEPT", Proto: "udp", Source: "203.0.113.20", DPort: "51820", Enable: 1, Comment: "proxcloud:tunnel:site-a"},
		{Type: "forward", Action: "DROP", Source: "10.101.0.0/16", Enable: 1, Comment: "proxcloud:tunnel:site-a"},
		{Type: "forward", Action: "DROP", Dest: "10.101.0.0/16", Enable: 1, Comment: "proxcloud:tunnel:site-a"},
		{Type: "in", Action: "DROP", Source: "10.101.0.0/16", Enable: 1, Comment: "proxcloud:tunnel:site-a"},
	} {
		if place(got, w) < 0 {
			t.Errorf("no rule %+v in %+v", w, got)
		}
	}
	ensure("repeated", 0, siteA)
	ensure("a second location", 4, siteA, siteB)
	ensure("a location that is not given", 0, siteA)
	if r, err := srv.TunnelRemotes(ctx); err != nil || !reflect.DeepEqual(r, map[string]TunnelNames{"site-a": {[]string{siteA.RemotePool}, []string{siteA.RemoteAddress}}, "site-b": {[]string{siteB.RemotePool}, []string{siteB.RemoteAddress}}}) {
		t.Errorf("remotes %v, %v", r, err)
	}

	port := siteA
	port.Port = 51999
	ensure("another port", 2, port)
	if place(*rules, tunnelRules(siteA)[0]) >= 0 {
		t.Error("the old port is still open")
	}
	ensure("the port back", 2, siteA)

	drop := tunnelRules(siteA)[2]
	*rules = slices.Delete(*rules, place(*rules, drop), place(*rules, drop)+1)
	if err := srv.CheckTunnelRules(ctx, []Tunnel{siteA}); err == nil {
		t.Error("a deleted DROP passes the check")
	}
	ensure("a deleted DROP", 1+2*2, siteA)
	(*rules)[place(*rules, drop)].Enable = 0
	if err := srv.CheckTunnelRules(ctx, []Tunnel{siteA}); err == nil {
		t.Error("a disabled DROP passes the check")
	}
	ensure("a disabled DROP", 2+2*2, siteA)
	(*rules)[place(*rules, drop)].Iface = "vmbr0"
	if err := srv.CheckTunnelRules(ctx, []Tunnel{siteA}); err == nil {
		t.Error("a DROP limited to an interface passes the check")
	}
	ensure("a limited DROP", 2+2*2, siteA)

	// Interrupted between the new DROP and the ACCEPT, and between the two copies of the ACCEPT.
	i := place(*rules, p1)
	*rules = append(slices.Delete(*rules, i, i+1), p1)
	if err := srv.CheckTunnelRules(ctx, []Tunnel{siteA}); err == nil || srv.PeeringRulesPresent(*rules, "p1", []string{"10.100.1.0/24"}, []string{"10.101.1.0/24"}) {
		t.Errorf("an ACCEPT below the DROPs passes for one in force: %v", err)
	}
	ensure("an ACCEPT left below", 2, siteA)
	low := p1
	low.Pos = len(*rules)
	*rules = append(*rules, low)
	ensure("both copies there", 1, siteA)

	off := p1
	off.Enable = 0
	off.Comment = isolationComment + ":p9"
	*rules = append(*rules, off)
	ensure("an ACCEPT that is off stays off", 0, siteA)

	before := len(*rules)
	if err := srv.RemoveTunnelRules(ctx, "site-a"); err != nil {
		t.Fatal(err)
	}
	if r, _ := srv.TunnelRemotes(ctx); !reflect.DeepEqual(r, map[string]TunnelNames{"site-b": {[]string{siteB.RemotePool}, []string{siteB.RemoteAddress}}}) || len(*rules) != before-4 {
		t.Errorf("after the removal: %v, %+v", r, *rules)
	}
}

// fabricFake answers the two configurations of the fabric. A peer is the range of site-a; "" is a fabric without it, and
// a nil map is no fabric.
func fabricFake(peers map[string]string, rights *string) map[string]func(http.ResponseWriter, *http.Request) {
	which := func(r *http.Request) string {
		return map[bool]string{true: "running", false: "saved"}[r.URL.Query().Get("running") == "1"]
	}
	return map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/fabrics/fabric": func(w http.ResponseWriter, r *http.Request) {
			if _, ok := peers[which(r)]; !ok {
				fmt.Fprint(w, `{"data":[]}`)
				return
			}
			fmt.Fprint(w, `{"data":[{"id":"pcwan","protocol":"wireguard"}]}`)
		},
		"GET /api2/json/cluster/sdn/fabrics/node/pcwan": func(w http.ResponseWriter, r *http.Request) {
			p, ok := peers[which(r)]
			if !ok {
				dies(noFabric)(w, r)
				return
			}
			nodes := `{"node_id":"pve1","role":"internal"}`
			if p != "" {
				nodes += fmt.Sprintf(`,{"node_id":%q,"role":"external","allowed_ips":[%q]}`, PeerNodeName("site-a"), p)
			}
			fmt.Fprintf(w, `{"data":[%s]}`, nodes)
		},
		"GET /api2/json/access/permissions": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"data":{%q:{%s}}}`, r.URL.Query().Get("path"), *rights)
		},
	}
}

// A changed range: the old one keeps its DROPs at every moment while a saved or running peer has it, whatever fails.
func TestTunnelRulesChangedRange(t *testing.T) {
	const from, to = "10.101.0.0/16", "10.103.0.0/16"
	ctx := context.Background()
	moved := siteA
	moved.RemotePool = to
	peers, rights := map[string]string{"saved": from, "running": from}, `"Sys.Audit":1`
	srv, rules, writes := isolationFakeNodes(t, tunnelRules(siteA), fabricFake(peers, &rights))
	closed := func(pool string) bool {
		drops := tunnelRules(Tunnel{RemoteID: "site-a", RemotePool: pool})[1:]
		return !slices.ContainsFunc(drops, func(d FirewallRule) bool { return place(*rules, d) < 0 })
	}
	inner := srv.C.http.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	srv.C.http.Transport = holderRoundTrip(func(req *http.Request) (*http.Response, error) {
		for _, p := range peers {
			if p != "" && !closed(p) {
				t.Errorf("%s %s: a peer has %s without its DROPs: %+v", req.Method, req.URL.Path, p, *rules)
			}
		}
		return inner.RoundTrip(req)
	})
	ensure := func(what string, old bool) {
		t.Helper()
		if err := srv.EnsureTunnelRules(ctx, []Tunnel{moved}); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !closed(to) || closed(from) != old {
			t.Errorf("%s: the old range has its DROPs %v, want %v: %+v", what, closed(from), old, *rules)
		}
		before := *writes
		if err := srv.EnsureTunnelRules(ctx, []Tunnel{moved}); err != nil || *writes != before {
			t.Errorf("%s, repeated: %v, %d writes", what, err, *writes-before)
		}
	}
	ensure("before the command", true)
	peers["saved"] = ""
	ensure("the peer is gone from the saved fabric only", true)
	peers["saved"] = to
	ensure("before the apply", true)
	peers["running"], rights = "", ""
	before := *writes
	if err := srv.EnsureTunnelRules(ctx, []Tunnel{moved}); err == nil || *writes != before || !closed(from) {
		t.Errorf("the token may not see the running peer: %v, %d writes", err, *writes-before)
	}
	if err := srv.CheckTunnelRules(ctx, []Tunnel{moved}); err == nil {
		t.Error("a former range whose peer may be hidden passes the check")
	}
	peers["running"] = to
	ensure("after the apply", false)
}

// A gateway command that was made before runs on the node while the portal takes rules away, and the portal may stop at any
// request. The command does two steps: it saves the location, and it names it as a peer when it finds the ACCEPT and the
// DROPs. Wherever they fall, a peer never lacks a FORWARD DROP.
func TestTunnelRulesGoWhileTheCommandRuns(t *testing.T) {
	moved := siteA
	moved.RemotePool = "10.103.0.0/16"
	for name, work := range map[string]func(context.Context, *Service) error{
		"removal":      func(ctx context.Context, s *Service) error { return s.RemoveTunnelRules(ctx, "site-a") },
		"former range": func(ctx context.Context, s *Service) error { return s.EnsureTunnelRules(ctx, []Tunnel{moved}) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			peers, rights := map[string]string{"saved": ""}, `"Sys.Audit":1`
			srv, rules, _ := isolationFakeNodes(t, nil, fabricFake(peers, &rights))
			inner := srv.C.http.Transport
			if inner == nil {
				inner = http.DefaultTransport
			}
			has := func(want ...FirewallRule) bool {
				return !slices.ContainsFunc(want, func(r FirewallRule) bool { return place(*rules, r) < 0 })
			}
			// try answers the number of requests. The command saves and names before the requests save and link, and the portal
			// stops before the request stop.
			try := func(save, link, stop int) (n int, named bool, err error) {
				*rules, peers["saved"] = tunnelRules(siteA), ""
				look := func(n int) {
					if n == save {
						peers["saved"] = siteA.RemotePool
					}
					if n == link {
						named = has(tunnelRules(siteA)[:3]...)
					}
					if named && !has(tunnelRules(siteA)[1:3]...) {
						t.Fatalf("saved at %d, named at %d, stopped at %d: open at request %d: %+v", save, link, stop, n, *rules)
					}
				}
				srv.C.http.Transport = holderRoundTrip(func(req *http.Request) (*http.Response, error) {
					if n == stop {
						return nil, context.Canceled
					}
					look(n)
					n++
					return inner.RoundTrip(req)
				})
				err = work(context.Background(), srv)
				look(n)
				return n, named, err
			}
			const never = 1 << 20
			all, _, err := try(never, never, never)
			if err != nil || slices.ContainsFunc(*rules, func(r FirewallRule) bool { return cmp.Or(r.Source, r.Dest) == siteA.RemotePool }) {
				t.Fatalf("%v, %+v", err, *rules)
			}
			ran, refused := 0, 0
			for stop := range all + 1 { // all: it does not stop
				for save := range stop + 1 {
					for link := save; link <= stop; link++ {
						if _, named, _ := try(save, link, stop); named {
							ran++
						} else {
							refused++
						}
					}
				}
			}
			if ran == 0 || refused == 0 {
				t.Errorf("the command ran %d times and stopped %d times", ran, refused)
			}
		})
	}
}

// The location is in the fabric when its rules are to go: all four are there afterwards.
func TestRemoveTunnelRulesInUse(t *testing.T) {
	for _, which := range []string{"saved", "running"} {
		rights := `"Sys.Audit":1`
		srv, rules, _ := isolationFakeNodes(t, tunnelRules(siteA), fabricFake(map[string]string{which: siteA.RemotePool}, &rights))
		if err := srv.RemoveTunnelRules(context.Background(), "site-a"); err == nil || len(*rules) != 4 || srv.CheckTunnelRules(context.Background(), []Tunnel{siteA}) != nil {
			t.Errorf("%s: %v, %+v", which, err, *rules)
		}
	}
}

// The list of the fabrics omits pcwan, and the next read does not confirm that there is none: the former range keeps its
// DROPs. Only Proxmox's own word that the fabric does not exist lets them go.
func TestTunnelRulesFabricNotListed(t *testing.T) {
	ctx, rights := context.Background(), `"Sys.Audit":1`
	moved := siteA
	moved.RemotePool = "10.103.0.0/16"
	loc := PeerNodeName("site-a")
	status := func(code int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	for name, tc := range map[string]struct {
		nodes func(http.ResponseWriter, *http.Request)
		gone  bool
	}{
		"its nodes are there": {nodes: func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":[{"node_id":"pve1","role":"internal","peers":["type=external,node=%s,iface=pcwan"]},{"node_id":%[1]q,"role":"external","allowed_ips":[%q]}]}`, loc, siteA.RemotePool)
		}},
		"no nodes are seen": {nodes: func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"data":[]}`) }},
		"403":               {nodes: status(http.StatusForbidden)},
		"500":               {nodes: status(http.StatusInternalServerError)},
		"503":               {nodes: status(http.StatusServiceUnavailable)},
		"there is none":     {nodes: dies(noFabric), gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			routes := fabricFake(nil, &rights)
			routes["GET /api2/json/cluster/sdn/fabrics/node/pcwan"] = tc.nodes
			srv, rules, _ := isolationFakeNodes(t, tunnelRules(siteA), routes)
			if err := srv.EnsureTunnelRules(ctx, []Tunnel{moved}); (err == nil) != tc.gone {
				t.Errorf("ensure: %v", err)
			}
			for _, d := range tunnelRules(siteA)[1:] {
				if (place(*rules, d) < 0) != tc.gone {
					t.Errorf("the DROP %+v: gone %v, want %v", d, !tc.gone, tc.gone)
				}
			}
			for _, d := range tunnelRules(moved)[1:] {
				if place(*rules, d) < 0 {
					t.Errorf("no DROP %+v", d)
				}
			}
			if f, err := srv.C.PeeringFabric(ctx, "pve1"); (err == nil) != tc.gone || f.Exists {
				t.Errorf("fabric: %+v, %v", f, err)
			}
		})
	}
}

// Half of the DROPs of a former range is not enough while its peer runs, and the next call puts the other half back.
func TestTunnelRulesFormerRangeRepaired(t *testing.T) {
	rights := ""
	moved := siteA
	moved.RemotePool = "10.103.0.0/16"
	srv, rules, _ := isolationFakeNodes(t, append(tunnelRules(moved), tunnelRules(siteA)[1]), fabricFake(map[string]string{"running": siteA.RemotePool}, &rights))
	if err := srv.CheckTunnelRules(context.Background(), []Tunnel{moved}); err == nil {
		t.Error("a former range with one DROP passes the check")
	}
	if err := srv.EnsureTunnelRules(context.Background(), []Tunnel{moved}); err != nil || place(*rules, tunnelRules(siteA)[2]) < 0 {
		t.Errorf("%v: %+v", err, *rules)
	}
}

// Stopped between the new rule and the old one, a changed address or port leaves the old one open. The check says so.
func TestTunnelRulesInterruptedReplacement(t *testing.T) {
	port, address := siteA, siteA
	port.Port, address.RemoteAddress = 51999, "203.0.113.99"
	forward := FirewallRule{Type: "forward", Action: "ACCEPT", Enable: 1, Comment: tunnelComment + "site-a"}
	for name, stale := range map[string]FirewallRule{"port": tunnelRules(port)[0], "address": tunnelRules(address)[0], "an ACCEPT by hand": forward} {
		srv, rules, writes := isolationFake(t, append(tunnelRules(siteA), stale))
		if err := srv.CheckTunnelRules(context.Background(), []Tunnel{siteA}); err == nil || *writes != 0 {
			t.Errorf("%s: %v, %d writes", name, err, *writes)
		}
		if err := srv.EnsureTunnelRules(context.Background(), []Tunnel{siteA}); err != nil || place(*rules, stale) >= 0 || len(*rules) != 4 {
			t.Errorf("%s: %v, %+v", name, err, *rules)
		}
	}
}

// An ACCEPT of the operator above the DROPs opens the tunnel for everybody when it can match the remote range.
func TestTunnelRulesRefuseAnAcceptAbove(t *testing.T) {
	accept := func(src, dst string) FirewallRule {
		return FirewallRule{Type: "forward", Action: "ACCEPT", Source: src, Dest: dst, Enable: 1, Comment: "ops"}
	}
	off, in := accept("", ""), accept("", "")
	off.Enable, in.Type = 0, "in"
	group := FirewallRule{Type: "group", Action: "ops", Enable: 1}
	for name, tc := range map[string]struct {
		rule    FirewallRule
		refused bool
	}{
		"any to any":              {accept("", ""), true},
		"from the range":          {accept("10.101.7.0/24", "10.100.0.0/16"), true},
		"into the range":          {accept("10.100.1.0/24", "192.0.2.1,10.101.7.9"), true},
		"a span over the range":   {accept("10.100.1.0/24", "10.100.0.0-10.101.0.1"), true},
		"from anywhere":           {accept("", "192.0.2.0/24"), true},
		"an IP set":               {accept("+dc/ops", "192.0.2.0/24"), true},
		"an alias":                {accept("192.0.2.0/24", "dc/ops"), true},
		"a group that opens":      {group, true},
		"elsewhere":               {accept("192.0.2.0/24", "10.100.0.0/16"), false},
		"IPv6":                    {accept("2001:db8::/32", ""), false},
		"switched off":            {off, false},
		"to the node":             {in, false},
		"a group without forward": {FirewallRule{Type: "group", Action: "mgmt", Enable: 1}, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv, rules, writes := isolationFakeNodes(t, append([]FirewallRule{tc.rule}, tunnelRules(siteA)...), map[string]func(http.ResponseWriter, *http.Request){
				"GET /api2/json/cluster/firewall/groups/ops": func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, `{"data":[{"type":"forward","action":"ACCEPT","enable":1}]}`)
				},
				"GET /api2/json/cluster/firewall/groups/mgmt": func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, `{"data":[{"type":"in","action":"ACCEPT","enable":1}]}`)
				},
			})
			for what, err := range map[string]error{"ensure": srv.EnsureTunnelRules(context.Background(), []Tunnel{siteA}), "check": srv.CheckTunnelRules(context.Background(), []Tunnel{siteA})} {
				if (err != nil) != tc.refused {
					t.Errorf("%s: %v, want refused %v", what, err, tc.refused)
				}
			}
			if *writes != 0 {
				t.Errorf("%d writes", *writes)
			}
			// Below the DROPs it takes nothing of the tunnel.
			*rules = append(slices.Delete(*rules, 0, 1), tc.rule)
			if err := srv.CheckTunnelRules(context.Background(), []Tunnel{siteA}); err != nil {
				t.Errorf("below the DROPs: %v", err)
			}
		})
	}
}

func TestTunnelValues(t *testing.T) {
	srv, _, writes := isolationFake(t, nil)
	for name, change := range map[string]func(*Tunnel){
		"no ID": func(x *Tunnel) { x.RemoteID = "" }, "ID with a line": func(x *Tunnel) { x.RemoteID = "a\nb" }, "the same ID": func(x *Tunnel) { x.RemoteID = "site-b" },
		"no range": func(x *Tunnel) { x.RemotePool = "" }, "every address": func(x *Tunnel) { x.RemotePool = "0.0.0.0/0" }, "IPv6 range": func(x *Tunnel) { x.RemotePool = "2001:db8::/48" },
		"overlap": func(x *Tunnel) { x.RemotePool = "10.102.7.0/24" }, "text": func(x *Tunnel) { x.RemotePool = "$(id)" },
		"no address": func(x *Tunnel) { x.RemoteAddress = "" }, "a name": func(x *Tunnel) { x.RemoteAddress = "gw.example.test" }, "loopback": func(x *Tunnel) { x.RemoteAddress = "127.0.0.1" },
		"link-local": func(x *Tunnel) { x.RemoteAddress = "169.254.1.1" }, "multicast": func(x *Tunnel) { x.RemoteAddress = "224.0.0.1" }, "broadcast": func(x *Tunnel) { x.RemoteAddress = "255.255.255.255" },
		"unspecified": func(x *Tunnel) { x.RemoteAddress = "0.0.0.0" }, "IPv6": func(x *Tunnel) { x.RemoteAddress = "2001:db8::1" }, "mapped": func(x *Tunnel) { x.RemoteAddress = "::ffff:203.0.113.20" },
		"in its own range": func(x *Tunnel) { x.RemoteAddress = "10.101.0.1" }, "in another range": func(x *Tunnel) { x.RemoteAddress = "10.102.0.1" },
		"port 0": func(x *Tunnel) { x.Port = 0 }, "port 65536": func(x *Tunnel) { x.Port = 65536 }, "remote port": func(x *Tunnel) { x.RemotePort = 70000 },
		"short key": func(x *Tunnel) { x.RemoteKey = "AAAA" }, "zero key": func(x *Tunnel) { x.RemoteKey = strings.Repeat("A", 43) + "=" }, "key with a line": func(x *Tunnel) { x.RemoteKey = keyA + "\n" },
		"key with other padding bits": func(x *Tunnel) { x.RemoteKey = strings.Replace(keyA, "0c=", "0d=", 1) },
	} {
		bad := siteA
		change(&bad)
		if err := srv.EnsureTunnelRules(context.Background(), []Tunnel{siteB, bad}); err == nil {
			t.Errorf("%s: accepted for the rules", name)
		}
		if s, err := PeeringScript(PeeringSetup{Gateway: "pve1", Port: 51820, Peers: []Tunnel{siteB, bad}}); err == nil {
			t.Errorf("%s: accepted for the command:\n%s", name, s)
		}
	}
	if *writes != 0 {
		t.Errorf("%d writes", *writes)
	}
	private := siteA
	private.RemoteAddress, private.RemotePool = "192.168.7.2", "10.101.3.4/16"
	if ts, err := canonicalTunnels([]Tunnel{private}); err != nil || ts[0].RemotePool != "10.101.0.0/16" || private.RemotePool != "10.101.3.4/16" {
		t.Errorf("a private line: %+v, %v", ts, err)
	}
}

func TestPeeringFabric(t *testing.T) {
	locA, locB := PeerNodeName("site-a"), PeerNodeName("site-b")
	if !peerNode.MatchString(locA) || !wireNode.MatchString(locA) || locA == locB || locA != PeerNodeName("site-a") || PeerNodeName(locA) != locA {
		t.Fatalf("names %s %s", locA, locB)
	}
	const fabric = `[{"id":"other","protocol":"ospf"},{"id":"pcwan","protocol":"wireguard","persistent_keepalive":25}]`
	gw := func(peers string) string {
		return `{"fabric_id":"pcwan","node_id":"pve1","protocol":"wireguard","role":"internal","interfaces":["name=pcwan,listen_port=51820,public_key=` + keyG + `,mtu=1420"]` + peers + `}`
	}
	a := `{"fabric_id":"pcwan","node_id":"` + locA + `","protocol":"wireguard","role":"external","public_key":"` + keyA + `","endpoint":"203.0.113.20:51821","allowed_ips":["10.101.0.0/16"]}`
	peerA := `,"peers":["type=external,node=` + locA + `,iface=pcwan"]`
	one, two := []string{"10.101.0.0/16"}, []string{"10.101.0.0/16", "10.101.0.0/16"}
	peers := map[string]FabricPeer{locA: {Key: keyA, Endpoint: "203.0.113.20:51821", AllowedIPs: []string{"10.101.0.0/16"}}}
	noRoute := strings.Replace(peerA, "iface=pcwan", "iface=pcwan,skip_route_generation=1", 1)
	unrouted := map[string]FabricPeer{locA: {Key: keyA, Endpoint: "203.0.113.20:51821", AllowedIPs: []string{"10.101.0.0/16"}, NoRoute: true}}
	now := time.Unix(1_800_000_000, 0)
	live := func(status string, ago time.Duration) string {
		return fmt.Sprintf(`[{"neighbor":"203.0.113.20:51821","status":%q,"interface":"pcwan","public-key":%q,"latest-handshake":%d}]`, status, keyA, now.Add(-ago).Unix())
	}
	type site struct{ fabric, nodes string }
	for name, tc := range map[string]struct {
		saved, running site
		live           string
		want           PeeringFabric
		alive, fails   bool
		hidden         bool // the token has no right on the gateway
	}{
		"none":                {},
		"another fabric":      {saved: site{fabric: `[{"id":"other","protocol":"ospf"}]`}},
		"may not be read":     {saved: site{nodes: "403"}, fails: true},
		"key only":            {saved: site{fabric, "[" + gw("") + "]"}, want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Peers: map[string]FabricPeer{}}},
		"saved, not run":      {saved: site{fabric, "[" + gw(peerA) + "," + a + "]"}, want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Ranges: one, Peers: peers}},
		"not named as peer":   {saved: site{fabric, "[" + gw("") + "," + a + "]"}, want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Ranges: one, Peers: map[string]FabricPeer{}}},
		"peer not listed":     {saved: site{fabric, "[" + gw(peerA) + "]"}, fails: true},
		"gateway hidden":      {saved: site{fabric, "[" + a + "]"}, hidden: true, fails: true},
		"gateway hidden, run": {running: site{fabric, "[" + a + "]"}, live: live("active", time.Minute), hidden: true, fails: true},
		"no gateway yet":      {saved: site{fabric, "[]"}, want: PeeringFabric{Exists: true, Peers: map[string]FabricPeer{}}},
		"no route, saved": {saved: site{fabric, "[" + gw(noRoute) + "," + a + "]"}, running: site{fabric, "[" + gw(peerA) + "," + a + "]"}, live: "[]",
			want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Ranges: two, Peers: unrouted, Running: peers, Neighbors: map[string]Neighbor{}}},
		"no route, running": {saved: site{fabric, "[" + gw(peerA) + "," + a + "]"}, running: site{fabric, "[" + gw(noRoute) + "," + a + "]"}, live: "[]",
			want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Ranges: two, Peers: peers, Running: unrouted, Neighbors: map[string]Neighbor{}}},
		"running, no longer saved": {running: site{fabric, "[" + gw(peerA) + "," + a + "]"}, live: live("active", time.Minute), alive: true,
			want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Ranges: one, Running: peers, Neighbors: map[string]Neighbor{keyA: {"active", now.Add(-time.Minute)}}}},
		"stale handshake": {saved: site{fabric, "[" + gw(peerA) + "," + a + "]"}, running: site{fabric, "[" + gw(peerA) + "," + a + "]"}, live: live("active", 4*time.Minute),
			want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Ranges: two, Peers: peers, Running: peers, Neighbors: map[string]Neighbor{keyA: {"active", now.Add(-4 * time.Minute)}}}},
		"idle": {running: site{fabric, "[" + gw(peerA) + "," + a + "]"}, live: live("idle", time.Minute),
			want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Ranges: one, Running: peers, Neighbors: map[string]Neighbor{keyA: {"idle", now.Add(-time.Minute)}}}},
		"never answered": {running: site{fabric, "[" + gw(peerA) + "," + a + "]"}, live: `[{"status":"down","public-key":"` + keyA + `"}]`,
			want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Ranges: one, Running: peers, Neighbors: map[string]Neighbor{keyA: {Status: "down"}}}},
		"the node is off": {running: site{fabric, "[" + gw(peerA) + "," + a + "]"}, live: "595", fails: true, want: PeeringFabric{Exists: true, PublicKey: keyG, Port: 51820, Ranges: one, Running: peers}},
		"another node": {saved: site{fabric, "[" + gw("") + `,{"node_id":"pve2","role":"internal"}]`},
			want: PeeringFabric{Exists: true, Foreign: true, PublicKey: keyG, Port: 51820, Peers: map[string]FabricPeer{}}},
		"another type": {saved: site{`[{"id":"pcwan","protocol":"ospf"}]`, `[{"node_id":"pve1"}]`}, want: PeeringFabric{Exists: true, Foreign: true, Peers: map[string]FabricPeer{}}},
		"an address of the interface": {saved: site{fabric, "[" + strings.Replace(gw(""), "mtu=1420", "mtu=1420,ip=192.0.2.1/32", 1) + "]"},
			want: PeeringFabric{Exists: true, Foreign: true, PublicKey: keyG, Port: 51820, Peers: map[string]FabricPeer{}}},
		"another interface": {saved: site{fabric, `[{"node_id":"pve1","role":"internal","interfaces":["name=wg7,listen_port=1"]}]`},
			want: PeeringFabric{Exists: true, Foreign: true, Peers: map[string]FabricPeer{}}},
	} {
		t.Run(name, func(t *testing.T) {
			answer := func(pick func(site) string) func(http.ResponseWriter, *http.Request) {
				return func(w http.ResponseWriter, r *http.Request) {
					s := tc.saved
					if r.URL.Query().Get("running") == "1" {
						s = tc.running
					}
					switch body := pick(s); body {
					case "403":
						w.WriteHeader(http.StatusForbidden)
					case "":
						dies(noFabric)(w, r)
					default:
						fmt.Fprintf(w, `{"data":%s}`, body)
					}
				}
			}
			_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
				"GET /api2/json/cluster/sdn/fabrics/fabric": answer(func(s site) string {
					if s.fabric == "" {
						return "[]"
					}
					return s.fabric
				}),
				"GET /api2/json/cluster/sdn/fabrics/node/pcwan": answer(func(s site) string { return s.nodes }),
				"GET /api2/json/access/permissions": func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprintf(w, `{"data":{"/nodes/pve1":{%s}}}`, map[bool]string{false: `"Sys.Audit":1`}[tc.hidden])
				},
				"GET /api2/json/nodes/pve1/sdn/fabrics/pcwan/neighbors": func(w http.ResponseWriter, _ *http.Request) {
					if tc.live == "595" {
						w.WriteHeader(595)
						return
					}
					fmt.Fprintf(w, `{"data":%s}`, tc.live)
				},
			})
			got, err := c.PeeringFabric(context.Background(), "pve1")
			if (err != nil) != tc.fails || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%+v, %v\nwant %+v", got, err, tc.want)
			}
			if alive := got.Neighbors[keyA].Alive(now); alive != tc.alive {
				t.Errorf("alive %v", alive)
			}
		})
	}
}
