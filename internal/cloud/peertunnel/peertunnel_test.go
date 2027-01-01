package peertunnel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud/peering"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// cluster is a Proxmox with a firewall and a WireGuard fabric. After each write, of anybody, it checks that a saved or
// running peer has both its DROPs: a stop right there must not leave an open tunnel.
type cluster struct {
	t      *testing.T
	id     string
	mu     sync.Mutex
	rules  []pve.FirewallRule
	writes []string // comments of the rules written and deleted
	// The fabric, nil = none, as the gateway command leaves it.
	saved, running *fabric
	key            string
	handshake      map[string]time.Time // by public key
	applies        int

	exits                        string
	away, legacy, foreign, quiet bool
	refuse                       func(comment string) bool
	asked                        func() // runs when somebody reads the fabric
	listed                       func() // runs when somebody reads the rules
	wiped                        bool   // somebody deleted rules by hand: until the repair is done DROPs are missing
}

type fabric struct {
	port  string
	peers map[string][3]string // name: key, endpoint, range
	// unnamed are locations that the command saved and the gateway does not name yet.
	unnamed map[string][3]string
}

func (c *cluster) closed(after string) {
	if c.wiped {
		return
	}
	for _, f := range []*fabric{c.saved, c.running} {
		if f == nil {
			continue
		}
		for name, p := range f.peers {
			for _, side := range []func(pve.FirewallRule) bool{
				func(r pve.FirewallRule) bool { return r.Source == p[2] && r.Dest == "" },
				func(r pve.FirewallRule) bool { return r.Dest == p[2] && r.Source == "" },
			} {
				if !slices.ContainsFunc(c.rules, func(r pve.FirewallRule) bool {
					return r.Type == "forward" && r.Action == "DROP" && r.Enable == 1 && side(r)
				}) {
					c.t.Errorf("%s after %s: peer %s with %s lacks a FORWARD DROP", c.id, after, name, p[2])
				}
			}
		}
	}
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.away {
		http.Error(w, "off", http.StatusServiceUnavailable)
		return
	}
	path, running := strings.TrimPrefix(r.URL.Path, "/api2/json"), r.URL.Query().Get("running") == "1"
	f := c.saved
	if running {
		f = c.running
	}
	var data any = []any{}
	switch r.Method + " " + path {
	case "GET /cluster/firewall/options":
		data = map[string]int{"enable": 1}
	case "GET /nodes":
		data = []pve.Node{{Node: "gw", Status: "online"}}
	case "GET /nodes/gw/firewall/options":
		data = map[string]int{"nftables": 1}
		if c.legacy {
			data = map[string]int{"nftables": 0}
		}
	case "GET /cluster/resources", "GET /cluster/firewall/groups", "GET /cluster/firewall/ipset", "GET /nodes/gw/firewall/rules":
	case "GET /nodes/gw/apt/versions":
		data = []any{map[string]string{"Package": "pve-manager", "CurrentState": "Installed", "Version": "9.3.1"}}
	case "GET /cluster/sdn/zones":
		data = []pve.SDNZone{{Zone: "shared", Type: "evpn", ExitNodes: c.exits}}
	case "GET /access/permissions":
		data = map[string]any{r.URL.Query().Get("path"): map[string]int{"Sys.Audit": 1}}
	case "GET /cluster/sdn/fabrics/fabric":
		if c.asked != nil {
			c.asked()
		}
		if f != nil {
			data = []any{map[string]string{"id": "pcwan", "protocol": "wireguard"}}
		}
	case "GET /cluster/sdn/fabrics/node/pcwan":
		if f == nil {
			http.NotFound(w, r) // package pve's tests have Proxmox's own words
			return
		}
		nodes, refs := []any{}, []string{}
		for name, p := range f.peers {
			nodes = append(nodes, map[string]any{"node_id": name, "role": "external", "public_key": p[0], "endpoint": p[1], "allowed_ips": []string{p[2]}})
			refs = append(refs, "type=external,node="+name+",iface=pcwan")
		}
		for name, p := range f.unnamed {
			nodes = append(nodes, map[string]any{"node_id": name, "role": "external", "public_key": p[0], "endpoint": p[1], "allowed_ips": []string{p[2]}})
		}
		gateway := "gw"
		if c.foreign {
			gateway = "somebody"
		}
		nodes = append(nodes, map[string]any{"node_id": gateway, "role": "internal", "peers": refs,
			"interfaces": []string{"name=pcwan,listen_port=" + f.port + ",public_key=" + c.key}})
		data = nodes
	case "GET /nodes/gw/sdn/fabrics/pcwan/neighbors":
		if c.quiet {
			w.WriteHeader(595)
			return
		}
		live := []any{}
		for key, at := range c.handshake {
			live = append(live, map[string]any{"status": "active", "public-key": key, "latest-handshake": at.Unix()})
		}
		data = live
	case "GET /cluster/firewall/rules":
		if c.listed != nil {
			c.listed()
		}
		for i := range c.rules {
			c.rules[i].Pos, c.rules[i].Digest = i, "fixture"
		}
		data = append([]pve.FirewallRule{}, c.rules...)
	case "POST /cluster/firewall/rules":
		_ = r.ParseForm()
		v := r.PostForm.Get
		on, _ := strconv.Atoi(v("enable"))
		if c.refuse != nil && c.refuse(v("comment")) {
			http.Error(w, "refused", http.StatusBadRequest)
			return
		}
		c.rules = append([]pve.FirewallRule{{Type: v("type"), Action: v("action"), Source: v("source"), Dest: v("dest"),
			Proto: v("proto"), DPort: v("dport"), Comment: v("comment"), Enable: on}}, c.rules...)
		c.writes = append(c.writes, v("comment"))
		c.closed("a rule was added")
	case "PUT /cluster/sdn":
		c.running = c.saved
		c.applies++
		data = nil
		c.closed("an apply")
	default:
		pos, err := strconv.Atoi(strings.TrimPrefix(path, "/cluster/firewall/rules/"))
		if r.Method != http.MethodDelete || err != nil {
			c.t.Errorf("unexpected request %s %s", r.Method, path)
			http.NotFound(w, r)
			return
		}
		if c.refuse != nil && c.refuse(c.rules[pos].Comment) {
			http.Error(w, "refused", http.StatusBadRequest)
			return
		}
		c.writes = append(c.writes, c.rules[pos].Comment)
		c.rules = slices.Delete(c.rules, pos, pos+1)
		c.closed("a rule was deleted")
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (c *cluster) do(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn()
}

// written are the comments of the rules changed since the last call.
func (c *cluster) written() (out []string) {
	c.do(func() { out, c.writes = c.writes, nil })
	return out
}

func (c *cluster) tunnelRules(remote string) (out []pve.FirewallRule) {
	c.do(func() {
		for _, r := range c.rules {
			if r.Comment == "proxcloud:tunnel:"+remote {
				out = append(out, r)
			}
		}
	})
	return out
}

var scriptPeers = regexp.MustCompile(`(?s)PC_PEERS='([^']*)'`)
var scriptPort = regexp.MustCompile(`PC_PORT='(\d+)'`)

// run does to the saved fabric what the gateway command does. Package pve tests that the command itself stops without the
// DROPs; here they must be there.
func (c *cluster) run(script string) {
	c.t.Helper()
	m, port := scriptPeers.FindStringSubmatch(script), scriptPort.FindStringSubmatch(script)
	if m == nil || port == nil {
		c.t.Fatalf("no gateway command: %q", script)
	}
	c.do(func() {
		next := &fabric{port: port[1], peers: map[string][3]string{}}
		for line := range strings.Lines(m[1]) {
			p := strings.Fields(line)
			if len(p) != 4 {
				continue
			}
			if p[1] == "-" && c.saved != nil {
				p[1] = c.saved.peers[p[0]][0]
			}
			if p[1] != "-" && p[1] != "" {
				next.peers[p[0]] = [3]string{p[1], p[2], p[3]}
			}
		}
		if c.saved = next; c.key == "" {
			c.key = base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%-32s", c.id)))
		}
		c.closed("the command")
	})
}

type conflicts struct{ between, incomplete map[string]string }

func (c conflicts) Between(a, b string) string  { return c.between[min(a, b)+"|"+max(a, b)] }
func (c conflicts) Incomplete(id string) string { return c.incomplete[id] }

type fixture struct {
	*testing.T
	*Tunnels
	db       *pgdoc.DB
	clusters map[string]*cluster
	busy     bool
	waiting  func() // runs while somebody waits for the lock
	conflicts
}

var pools = map[string]string{"east": "10.30.0.0/16", "west": "10.40.0.0/16", "north": "10.50.0.0/16"}
var addresses = map[string]string{"east": "203.0.113.10", "west": "203.0.113.20", "north": "203.0.113.30"}

func newFixture(t *testing.T, ids ...string) *fixture {
	t.Helper()
	dsn := os.Getenv("TEMPLATEUPDATES_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set TEMPLATEUPDATES_TEST_POSTGRES to a disposable loopback PostgreSQL DSN")
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() != "127.0.0.1" {
		t.Fatal("TEMPLATEUPDATES_TEST_POSTGRES must be a loopback PostgreSQL URL")
	}
	f := &fixture{T: t, clusters: map[string]*cluster{}, conflicts: conflicts{map[string]string{}, map[string]string{}}}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	f.must(err)
	name := pgx.Identifier{"peertunnel_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name.Sanitize())
	f.must(err)
	u.Path = "/" + name[0]
	f.db, err = pgdoc.Connect(ctx, u.String())
	f.must(err)
	t.Cleanup(func() {
		_ = f.db.Close(ctx)
		_, _ = admin.Exec(ctx, "DROP DATABASE "+name.Sanitize()+" WITH (FORCE)")
		admin.Close()
	})
	rows := peering.NewRepo(f.db)
	f.must(rows.Ensure(ctx))
	f.must(f.db.C("externalService").Ensure(ctx))
	for _, id := range ids {
		c := &cluster{t: t, id: id, exits: "gw", handshake: map[string]time.Time{}}
		server := httptest.NewServer(c)
		t.Cleanup(server.Close)
		f.clusters[id] = c
		f.must(f.db.C("externalService").Upsert(ctx, id, pgdoc.M{"type": externalservice.TypeCloud, "name": id, "config": pgdoc.M{
			"provider": "proxmox", "apiUrl": server.URL, "tokenId": "fixture@pve!test",
			"network": pgdoc.M{"defaultZone": "shared", "cidrPool": pools[id]}}, "secret": pgdoc.M{"tokenSecret": "fixture"}}))
	}
	held := make(chan struct{}, 1)
	f.Tunnels = New(externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("")), rows,
		func(es *externalservice.ExternalService) (*pve.Service, error) {
			s, err := pve.NewService(es.PVEConfig(), es.ID, "pc-")
			if err == nil {
				s.ApplyGuardOff = true
			}
			return s, err
		},
		func(ctx, _ context.Context) (context.Context, func(), bool, error) {
			if f.waiting != nil {
				f.waiting()
			}
			if f.busy {
				return nil, nil, false, nil
			}
			select {
			case held <- struct{}{}:
				return ctx, func() { <-held }, true, nil
			case <-time.After(time.Second):
				return nil, nil, false, nil
			}
		})
	return f
}

func (f *fixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) check(context.Context) (Conflicts, error) { return f.conflicts, nil }

// compared is package admin's.
func (f *fixture) compared(ctx context.Context, fn func(context.Context) error) error {
	return f.db.WithTx(ctx, func(ctx context.Context) error {
		if err := f.db.LockXact(ctx, externalservice.PVEProvidersLock); err != nil {
			return err
		}
		return fn(ctx)
	})
}

// store is what package admin does, without the rest of the page.
func (f *fixture) store(id string) Store {
	return func(ctx context.Context, g *externalservice.PVEPeeringGateway, unchanged func(context.Context) error) error {
		return f.compared(ctx, func(ctx context.Context) error {
			if err := unchanged(ctx); err != nil {
				return err
			}
			_, err := f.db.C("externalService").SetByID(ctx, id, pgdoc.M{"config.network.peering": pgdoc.M{"enabled": true, "gateway": g}}, nil)
			return err
		})
	}
}

func (f *fixture) set(id string, g *externalservice.PVEPeeringGateway) error {
	return f.SetGateway(f.Context(), id, g, f.check, f.store(id))
}

func at(id string) *externalservice.PVEPeeringGateway {
	return &externalservice.PVEPeeringGateway{Address: addresses[id], Port: 51820}
}

// refused wants a 409 with the text.
func (f *fixture) refused(err error, text string) {
	f.Helper()
	var he *httpx.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusConflict || !strings.Contains(err.Error(), text) {
		f.Fatalf("want 409 with %q, have %v", text, err)
	}
}

func (f *fixture) state(id, other, state string, where ...string) Peer {
	f.Helper()
	v, err := f.View(f.Context(), id, f.check)
	f.must(err)
	i := slices.IndexFunc(v.Peers, func(p Peer) bool { return p.ServiceID == other })
	if i < 0 || v.Peers[i].State != state || !slices.Equal(v.Peers[i].Where, where) {
		f.Fatalf("%s sees %+v, want %s %s %v", id, v.Peers, other, state, where)
	}
	return v.Peers[i]
}

// command gets the command of a location and runs it there.
func (f *fixture) command(id string, complete bool) string {
	f.Helper()
	c, err := f.Command(f.Context(), id, f.check, f.compared)
	f.must(err)
	if c.Complete != complete {
		f.Fatalf("%s: complete %v, want %v", id, c.Complete, complete)
	}
	f.clusters[id].run(c.Script)
	return c.Script
}

func (f *fixture) answers(a, b string, ago time.Duration) {
	c, key := f.clusters[a], f.clusters[b].key
	c.do(func() { c.handshake[key] = time.Now().Add(-ago) })
}

// join connects two locations.
func (f *fixture) join(a, b string) {
	f.Helper()
	for _, id := range []string{a, b} {
		f.must(f.set(id, at(id)))
	}
	f.command(a, false)
	f.command(b, true)
	f.command(a, true)
	for _, id := range []string{a, b} {
		f.must(f.Apply(f.Context(), id))
	}
	f.answers(a, b, time.Minute)
	f.state(a, b, Connected)
}

func TestTunnelFromNothingToConnected(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east, west := t.Context(), f.clusters["east"], f.clusters["west"]
	f.state("east", "west", NotSetUp, "east", "west")
	_, err := f.Command(ctx, "east", f.check, f.compared)
	f.refused(err, "Set the gateway")
	f.must(f.set("east", at("east")))
	f.state("west", "east", NotSetUp, "west")
	f.must(f.set("west", at("west")))
	f.state("east", "west", CommandNeeded, "east", "west")
	if v, err := f.View(ctx, "east", f.check); err != nil || v.Gateways.Node != "gw" || v.PublicKey != "" || v.TunnelConnections != 0 {
		t.Fatalf("view %+v, %v", v, err)
	}
	if n := len(east.written()) + len(west.written()); n != 0 {
		t.Fatalf("%d rules changed before there was a command", n)
	}
	f.refused(f.Apply(ctx, "east"), "nothing to apply")

	script := f.command("east", false)
	if !strings.Contains(script, "203.0.113.20:51820 10.40.0.0/16") || len(east.tunnelRules("west")) != 4 || len(west.written()) != 0 {
		t.Fatalf("first command of east: %+v", east.rules)
	}
	f.state("east", "west", CommandNeeded, "west")
	f.command("west", true)
	f.state("west", "east", CommandNeeded, "east")
	f.command("east", true)
	f.state("east", "west", ApplyNeeded, "east", "west")
	f.refused(f.Check(ctx, "east", "west"), "not connected")

	// A customer's network change starts the saved tunnel too. The cluster checks that the DROPs stand.
	es, err := f.providers.Get(ctx, "east")
	f.must(err)
	ps, err := f.pveFor(es)
	f.must(err)
	f.must(ps.ApplyAndWait(ctx))
	f.state("east", "west", ApplyNeeded, "west")
	f.must(f.Apply(ctx, "west"))
	f.state("east", "west", NoAnswer)
	f.refused(f.Check(ctx, "east", "west"), "No answer")

	f.answers("west", "east", time.Minute) // one end is enough
	if p := f.state("east", "west", Connected); p.HandshakeAt == nil || time.Since(*p.HandshakeAt) > 2*time.Minute {
		t.Fatalf("connected, last seen %v", p.HandshakeAt)
	}
	f.must(f.Check(ctx, "east", "west"))
	f.must(f.Check(ctx, "west", "east"))
	f.answers("west", "east", 4*time.Minute)
	if p := f.state("east", "west", NoAnswer); p.HandshakeAt == nil {
		t.Fatal("the last handshake is not shown")
	}
	f.refused(f.Check(ctx, "east", "west"), "No answer")
	f.answers("east", "west", time.Second)
	f.must(f.Check(ctx, "east", "west"))

	for name, tc := range map[string]struct {
		change, back func()
		text         string
	}{
		"second exit node": {func() { west.exits = "gw,gw2" }, func() { west.exits = "gw" }, "not connected"},
		"cluster off":      {func() { west.away = true }, func() { west.away = false }, "No answer"},
		"gateway off":      {func() { east.quiet = true }, func() { east.quiet = false }, "No answer"},
		"a DROP gone":      {func() { east.rules[1].Enable = 0 }, func() { east.rules[1].Enable = 1 }, "not connected"},
	} {
		(east).do(tc.change)
		err := f.Check(ctx, "east", "west")
		f.refused(err, tc.text)
		for _, private := range append(slices.Collect(maps.Values(addresses)), east.key, west.key) {
			if strings.Contains(err.Error(), private) {
				t.Errorf("%s: a customer reads %q", name, err)
			}
		}
		if name == "cluster off" {
			if p := f.state("east", "west", NoAnswer); p.Reason == "" {
				t.Error("no note about the location that is off")
			}
		}
		(east).do(tc.back)
	}
	_, err = f.db.C("externalService").SetByID(ctx, "west", pgdoc.M{"config.network.peering.gateway.draining": true}, nil)
	f.must(err)
	f.refused(f.Check(ctx, "east", "west"), "not connected")
	f.must(f.set("west", at("west"))) // the same values again
	f.must(f.Check(ctx, "east", "west"))
}

func TestNoCommandAndNoApplyWithoutRules(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east := t.Context(), f.clusters["east"]
	east.legacy = true
	f.refused(f.set("east", at("east")), "not in force")
	east.legacy, east.exits = false, "gw,gw2"
	f.refused(f.set("east", at("east")), "exactly one")
	east.exits = "gw"
	for address, port := range map[string]int{"10.30.1.1": 51820, "gateway.example": 51820, "fd00::1": 51820, "127.0.0.1": 51820, "203.0.113.10": 0} {
		var he *httpx.HTTPError
		if err := f.set("east", &externalservice.PVEPeeringGateway{Address: address, Port: port}); !errors.As(err, &he) || he.Status != http.StatusBadRequest {
			t.Errorf("%s port %d: %v", address, port, err)
		}
	}
	f.refused(f.set("east", &externalservice.PVEPeeringGateway{Node: "other", Address: addresses["east"], Port: 51820}), "Only the node gw")
	f.must(f.set("east", at("east")))
	f.must(f.set("west", at("west")))

	none := func(text string) {
		t.Helper()
		c, err := f.Command(ctx, "east", f.check, f.compared)
		f.refused(err, text)
		if c.Script != "" {
			t.Fatal("a command came with the refusal")
		}
	}
	n := 0
	east.refuse = func(string) bool { n++; return n > 2 }
	none("not in place")
	east.refuse = nil
	east.legacy = true
	none("not in force")
	east.legacy, f.busy = false, true
	none("Another network change")
	f.refused(f.Apply(ctx, "east"), "Another network change")
	f.busy = false
	east.saved, east.foreign = &fabric{port: "1"}, true
	none("did not make")
	f.refused(f.Apply(ctx, "east"), "did not make")
	east.saved, east.foreign = nil, false

	f.command("west", false)
	f.command("east", true)
	east.do(func() {
		east.rules = slices.DeleteFunc(east.rules, func(r pve.FirewallRule) bool { return r.Dest == pools["west"] })
	})
	f.refused(f.Apply(ctx, "east"), "not in place")
	east.do(func() { east.legacy = true })
	f.refused(f.Apply(ctx, "east"), "not in force")
	if east.applies != 0 {
		t.Fatal("applied without its DROPs")
	}
	east.do(func() { east.legacy = false })
}

func TestRepair(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east := t.Context(), f.clusters["east"]
	f.join("east", "west")
	whole := east.tunnelRules("west")
	wipe := func() { east.do(func() { east.rules, east.wiped = nil, true }) }
	same := func(what string) {
		t.Helper()
		east.do(func() { east.wiped = false; east.closed(what) })
		got := east.tunnelRules("west")
		for _, w := range whole {
			if !slices.ContainsFunc(got, func(r pve.FirewallRule) bool { r.Pos = w.Pos; return reflect.DeepEqual(r, w) }) {
				t.Fatalf("%s: %+v, want %+v", what, got, whole)
			}
		}
		if len(got) != len(whole) {
			t.Fatalf("%s: %+v, want %+v", what, got, whole)
		}
	}
	east.written()
	f.busy = true // nothing to do takes no lock
	f.Repair(ctx)
	f.busy = false
	if w := east.written(); len(w) != 0 {
		t.Fatalf("rewritten for nothing: %v", w)
	}
	_, err := f.db.C("externalService").SetByID(ctx, "east", pgdoc.M{"config.network.peering.enabled": false}, nil) // for customers only
	f.must(err)
	wipe()
	f.Repair(ctx)
	same("all rules gone")

	// West takes its gateway away and comes back with another range. East's tunnel still carries the former one.
	_, err = f.db.C("externalService").SetByID(ctx, "west", nil, []string{"config.network.peering.gateway"})
	f.must(err)
	wipe()
	f.Repair(ctx)
	same("a location without a gateway that is still a peer")
	_, err = f.db.C("externalService").SetByID(ctx, "west", pgdoc.M{"config.network.cidrPool": "10.60.0.0/16",
		"config.network.peering.gateway": at("west")}, nil)
	f.must(err)
	_, err = f.db.C("externalService").SetByID(ctx, "west", pgdoc.M{"config.network.peering.gateway.node": "gw"}, nil)
	f.must(err)
	east.written()
	f.Repair(ctx)
	if w := east.written(); len(w) != 0 {
		t.Fatalf("rules for a range that no command let in: %v", w)
	}
	got, err := f.Command(ctx, "east", f.check, f.compared)
	f.must(err)
	if n := len(east.tunnelRules("west")); n != 7 {
		t.Fatalf("%d rules for the former and the new range, want 7", n)
	}
	east.written()
	f.Repair(ctx)
	if w := east.written(); len(w) != 0 {
		t.Fatalf("the rules for the new range did not stay: %v", w)
	}
	east.run(got.Script)
	f.must(f.Apply(ctx, "east"))
	f.Repair(ctx)
	if rules := east.tunnelRules("west"); len(rules) != 4 || slices.ContainsFunc(rules, func(r pve.FirewallRule) bool { return r.Source == pools["west"] }) {
		t.Fatalf("the former range stayed: %+v", rules)
	}
}

func TestConflictingPair(t *testing.T) {
	f := newFixture(t, "east", "north", "west")
	ctx, east, north := t.Context(), f.clusters["east"], f.clusters["north"]
	f.between["east|north"] = `The tenant pool of "north" overlaps something on "east".`
	f.must(f.set("east", at("east")))
	f.refused(f.set("north", at("north")), "overlaps something")
	delete(f.between, "east|north")
	f.must(f.set("north", at("north")))
	f.between["east|north"] = `The tenant pool of "north" overlaps something on "east".`

	if p := f.state("east", "north", Overlap); !strings.Contains(p.Reason, "overlaps something") {
		t.Fatalf("reason %q", p.Reason)
	}
	_, err := f.Command(ctx, "east", f.check, f.compared)
	f.refused(err, "overlaps something") // the only other location
	f.must(f.set("west", at("west")))
	script := f.command("east", false)
	if strings.Contains(script, pools["north"]) || strings.Contains(script, addresses["north"]) {
		t.Fatal("the command names the location with the conflict")
	}
	f.command("north", false)
	f.command("west", true)
	f.command("east", true)
	f.command("north", true)
	for _, id := range []string{"east", "west", "north"} {
		f.must(f.Apply(ctx, id))
	}
	f.Repair(ctx)
	if slices.Contains(east.written(), "proxcloud:tunnel:north") || slices.Contains(north.written(), "proxcloud:tunnel:east") {
		t.Fatal("something was written for the pair with the conflict")
	}
	f.answers("east", "west", 0)
	f.answers("north", "west", 0)
	f.state("east", "west", Connected)
	f.state("west", "north", Connected)
	f.refused(f.Check(ctx, "east", "north"), "not connected")

	// A conflict, and then a location that cannot be read, after the pair works: it stays as it is.
	for range 2 {
		before := east.saved
		script = f.command("east", true)
		if !reflect.DeepEqual(before, east.saved) {
			t.Fatalf("a working pair changed: %+v, before %+v", east.saved, before)
		}
		f.Repair(ctx)
		if w := east.written(); len(w) != 0 {
			t.Fatalf("rules of a working pair changed: %v", w)
		}
		f.between["east|west"] = `Location "west" could not be checked: node.`
		f.incomplete["west"] = "node"
	}
	if p := f.state("east", "west", Connected); !strings.Contains(p.Reason, "could not be checked") {
		t.Fatalf("reason %q", p.Reason)
	}
}

func TestGatewayIsNeverPulledFromUnderATunnel(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east, west := t.Context(), f.clusters["east"], f.clusters["west"]
	f.join("east", "west")
	side := func(id string) peering.Side {
		cidr := netip.MustParsePrefix(pools[id]).Addr().String() + "/24"
		return peering.Side{ServiceID: id, ProjectID: "p-" + id, NetworkID: "n-" + id, VNet: "v" + id, CIDRs: []string{cidr}}
	}
	p, _, err := f.peerings.Request(ctx, peering.Peering{Requester: side("east"), Accepter: side("west")})
	f.must(err)
	_, err = f.peerings.Activate(ctx, p.ID, side("east"), side("west"), "", func(context.Context) error { return nil })
	f.must(err)
	if v, err := f.View(ctx, "west", f.check); err != nil || v.TunnelConnections != 1 {
		t.Fatalf("connections %d, %v", v.TunnelConnections, err)
	}
	moved := &externalservice.PVEPeeringGateway{Address: "203.0.113.99", Port: 51820}
	f.refused(f.set("east", nil), "Live peerings with other locations: 1")
	f.refused(f.set("east", moved), "Live peerings with other locations: 1")
	_, err = f.peerings.EndAll(ctx, "east", true)
	f.must(err)
	f.refused(f.set("east", nil), "Live peerings") // not read as gone yet
	f.must(f.peerings.Withdrawn(ctx, p.ID))

	east.written()
	f.refused(f.set("east", nil), "#remove-or-change-a-tunnel")
	east.do(func() { east.saved = nil })
	f.refused(f.set("east", nil), "#remove-or-change-a-tunnel") // it still runs
	f.refused(f.set("east", moved), "#remove-or-change-a-tunnel")
	f.Repair(ctx)
	if w := east.written(); len(w) != 0 || len(east.tunnelRules("west")) != 4 {
		t.Fatalf("rules changed while the tunnel runs: %v", w)
	}
	east.legacy = true // a tunnel can be taken away also there
	f.must(f.Apply(ctx, "east"))
	east.legacy = false

	east.do(func() { east.away = true })
	var he *httpx.HTTPError
	if err := f.set("east", nil); !errors.As(err, &he) || he.Status != http.StatusServiceUnavailable {
		t.Fatalf("a cluster that does not answer: %v", err)
	}
	n := 0
	east.do(func() { east.away, east.refuse = false, func(string) bool { n++; return n > 2 } })
	if err := f.set("east", nil); !errors.As(err, &he) || he.Status != http.StatusServiceUnavailable {
		t.Fatalf("interrupted: %v", err)
	}
	if s, err := f.sites(ctx); err != nil || s["east"].gw == nil {
		t.Fatalf("the gateway went before its rules: %v", err)
	}
	east.refuse = nil
	f.must(f.set("east", moved))
	if s, err := f.sites(ctx); err != nil || s["east"].gw.Address != moved.Address || s["east"].gw.Node != "gw" {
		t.Fatalf("the new gateway: %v", err)
	}
	f.must(f.set("east", nil))
	if rules := east.tunnelRules("west"); len(rules) != 0 {
		t.Fatalf("rules left: %+v", rules)
	}

	// West keeps the DROPs until the tunnel is gone there too.
	west.written()
	f.Repair(ctx)
	if w := west.written(); len(w) != 0 {
		t.Fatalf("west lost rules of a peer that it has: %v", w)
	}
	f.command("west", true)
	f.Repair(ctx)
	if len(west.tunnelRules("east")) != 4 {
		t.Fatal("west lost rules of a peer that still runs")
	}
	f.must(f.Apply(ctx, "west"))
	f.Repair(ctx)
	if rules := west.tunnelRules("east"); len(rules) != 0 {
		t.Fatalf("rules left at west: %+v", rules)
	}
}

// Two operators at two locations: what was compared must still hold when it is saved.
func TestGatewaySavedAgainstAnother(t *testing.T) {
	f := newFixture(t, "east", "west", "north")
	f.must(f.set("north", at("north")))
	err := f.SetGateway(t.Context(), "east", at("east"), func(context.Context) (Conflicts, error) {
		f.must(f.set("west", at("west")))
		return f.conflicts, nil
	}, f.store("east"))
	f.refused(err, "at the same time")
	f.must(f.set("east", at("east")))
}

func (f *fixture) config(id string, set pgdoc.M) {
	f.Helper()
	_, err := f.db.C("externalService").SetByID(f.Context(), id, set, nil)
	f.must(err)
}

func (f *fixture) unwritten(id, what string) {
	f.Helper()
	if w := f.clusters[id].written(); len(w) != 0 {
		f.Fatalf("%s: rules written: %v", what, w)
	}
}

// Another operator takes the gateway away while the command is made, and runs the command that was made before.
func TestCommandAndRemovalAtOneTime(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east, west := t.Context(), f.clusters["east"], f.clusters["west"]
	f.must(f.set("east", at("east")))
	f.must(f.set("west", at("west")))
	f.command("west", false)
	var once sync.Once
	var removal error
	west.do(func() { west.asked = func() { once.Do(func() { removal = f.set("east", nil) }) } })
	c, err := f.Command(ctx, "east", f.check, f.compared)
	f.must(err)
	f.refused(removal, "Another network change")
	if !c.Complete || len(east.tunnelRules("west")) != 4 {
		t.Fatalf("complete %v, rules %+v", c.Complete, east.rules)
	}
	// The command runs on the node between the look at the fabric and the removal of the rules.
	deleted := 0
	east.do(func() {
		east.refuse = func(string) bool {
			if deleted++; deleted == 1 {
				east.saved = &fabric{port: "51820", peers: map[string][3]string{pve.PeerNodeName("west"): {west.key, addresses["west"] + ":51820", pools["west"]}}}
				east.key = west.key
			}
			return false
		}
	})
	f.refused(f.set("east", nil), "#remove-or-change-a-tunnel")
	east.do(func() { east.refuse = nil; east.closed("the removal") })
	if s, err := f.sites(ctx); err != nil || s["east"].gw == nil || len(east.tunnelRules("west")) != 4 {
		t.Fatalf("the gateway or its rules went under a saved tunnel: %v, %+v", err, east.rules)
	}
	east.do(func() { east.saved = nil })
	f.must(f.set("east", nil))
}

// A command from before runs just before the first rule goes, and the removal stops after each deletion.
func TestRulesGoWhileACommandRuns(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east := t.Context(), f.clusters["east"]
	f.join("east", "west")
	peer, running := east.saved.peers[pve.PeerNodeName("west")], east.saved
	for name, remove := range map[string]func(){
		"repair":  func() { f.Repair(ctx) },
		"gateway": func() { _ = f.set("east", nil) },
	} {
		if name == "repair" {
			_, err := f.db.C("externalService").SetByID(ctx, "west", nil, []string{"config.network.peering.gateway"})
			f.must(err)
		}
		for stop := 1; stop <= 5; stop++ {
			for _, staged := range []string{"", "peer", "unnamed"} {
				f.config("east", pgdoc.M{"config.network.peering.gateway": pgdoc.M{"node": "gw", "address": addresses["east"], "port": 51820}})
				east.do(func() {
					east.saved, east.running = nil, nil
					c := "proxcloud:tunnel:west"
					east.rules = []pve.FirewallRule{
						{Type: "in", Action: "ACCEPT", Proto: "udp", Source: addresses["west"], DPort: "51820", Enable: 1, Comment: c},
						{Type: "forward", Action: "DROP", Source: pools["west"], Enable: 1, Comment: c},
						{Type: "forward", Action: "DROP", Dest: pools["west"], Enable: 1, Comment: c},
						{Type: "in", Action: "DROP", Source: pools["west"], Enable: 1, Comment: c},
					}
					n := 0
					east.refuse = func(string) bool {
						if n++; n == 1 && staged == "peer" {
							east.saved = running
						} else if n == 1 && staged == "unnamed" {
							east.saved = &fabric{port: "51820", unnamed: map[string][3]string{pve.PeerNodeName("west"): peer}}
						}
						return n > stop
					}
				})
				remove()
				east.do(func() { east.refuse = nil; east.closed(name) })
				drops := len(slices.DeleteFunc(east.tunnelRules("west"), func(r pve.FirewallRule) bool { return r.Action != "DROP" }))
				if staged != "" && drops != 3 || staged == "" && stop == 5 && drops != 0 {
					t.Errorf("%s, %q, stopped after %d: %d DROPs", name, staged, stop, drops)
				}
				f.Repair(ctx)
				if n := len(east.tunnelRules("west")); staged == "peer" && n != 4 {
					t.Errorf("%s, stopped after %d: %d rules after the next pass", name, stop, n)
				}
			}
		}
		f.config("west", pgdoc.M{"config.network.peering.gateway": pgdoc.M{"node": "gw", "address": addresses["west"], "port": 51820}})
	}
}

// A location is saved while the command reads the fabric or the rules: either the command sees it and writes nothing, or the save waits for the rules.
func TestSettingsSavedWhileTheRulesAreWritten(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east := t.Context(), f.clusters["east"]
	f.must(f.set("east", at("east")))
	f.must(f.set("west", at("west")))
	before, after := 0, 0
	for read := 1; ; read++ {
		f.config("east", pgdoc.M{"config.network.blockedCidrs": []string{}})
		n, saved := 0, make(chan error, 1)
		var early bool
		east.do(func() {
			east.rules = nil
			east.asked = func() {
				if n++; n != read {
					return
				}
				go func() {
					saved <- f.compared(ctx, func(ctx context.Context) error {
						_, err := f.db.C("externalService").SetByID(ctx, "east", pgdoc.M{"config.network.blockedCidrs": []string{pools["west"]}}, nil)
						return err
					})
				}()
				select {
				case err := <-saved:
					early, saved = true, make(chan error, 1)
					saved <- err
				case <-time.After(300 * time.Millisecond):
				}
			}
			east.listed = east.asked
		})
		east.written()
		_, err := f.Command(ctx, "east", f.check, f.compared)
		east.do(func() { east.asked, east.listed = nil, nil })
		if n < read {
			f.must(err)
			break
		}
		f.must(<-saved)
		if early {
			before++
			f.refused(err, "at the same time")
			f.unwritten("east", "saved before")
			continue
		}
		after++
		f.must(err)
		if len(east.tunnelRules("west")) != 4 {
			t.Fatalf("saved at read %d: %+v", read, east.rules)
		}
	}
	if before == 0 || after == 0 {
		t.Errorf("the save came %d times before the rules and %d times after them", before, after)
	}
}

func TestRepairLeavesAForeignFabricAlone(t *testing.T) {
	f := newFixture(t, "east", "west")
	east := f.clusters["east"]
	f.join("east", "west")
	_, err := f.db.C("externalService").SetByID(t.Context(), "west", nil, []string{"config.network.peering.gateway"})
	f.must(err)
	east.written()
	east.do(func() { east.foreign = true })
	f.Repair(t.Context())
	f.unwritten("east", "foreign fabric")
	if len(east.tunnelRules("west")) != 4 {
		t.Fatalf("rules went: %+v", east.rules)
	}
}

func TestRepairOfAPeerThatIsNoLocationAnyMore(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east := t.Context(), f.clusters["east"]
	f.join("east", "west")
	_, err := f.db.C("externalService").DeleteByID(ctx, "west")
	f.must(err)
	name := pve.PeerNodeName("west")
	restored := func(what string) {
		t.Helper()
		east.do(func() { east.rules, east.wiped = nil, true })
		f.Repair(ctx)
		east.do(func() { east.wiped = false; east.closed(what) })
		if n := len(east.tunnelRules(name)); n != 4 {
			t.Fatalf("%s: %d rules: %+v", what, n, east.rules)
		}
		east.written()
		f.Repair(ctx)
		f.unwritten("east", what)
	}
	restored("saved and running")
	f.command("east", true)
	restored("running")
	f.must(f.Apply(ctx, "east"))
	f.Repair(ctx)
	if rules := east.tunnelRules(name); len(rules) != 0 {
		t.Fatalf("rules left: %+v", rules)
	}
}

// The DROP is back and the ACCEPT of a customer stays below it: the next pass puts it on top.
func TestRepairEndsAnInterruptedRepair(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east := t.Context(), f.clusters["east"]
	f.join("east", "west")
	f.must(f.Check(ctx, "east", "west"))
	a, b := []string{"10.30.1.0/24"}, []string{"10.40.1.0/24"}
	both := a[0] + "," + b[0]
	const project = "proxcloud:isolation:p1"
	es, err := f.providers.Get(ctx, "east")
	f.must(err)
	ps, err := f.pveFor(es)
	f.must(err)
	present := func() (ok bool) {
		east.do(func() { ok = ps.PeeringRulesPresent(east.rules, "p1", a, b) })
		return ok
	}
	east.do(func() {
		east.rules = append([]pve.FirewallRule{{Type: "forward", Action: "ACCEPT", Source: both, Dest: both, Enable: 1, Comment: project}},
			slices.DeleteFunc(east.rules, func(r pve.FirewallRule) bool { return r.Type == "forward" && r.Dest == pools["west"] })...)
		east.refuse = func(comment string) bool { return comment == project }
	})
	f.Repair(ctx)
	if east.rules[0].Action != "DROP" || present() {
		t.Fatalf("an ACCEPT below a DROP counts as in place: %+v", east.rules)
	}
	f.refused(f.Check(ctx, "east", "west"), "not connected")
	east.do(func() { east.refuse = nil })
	f.Repair(ctx)
	if east.rules[0].Comment != project || len(east.rules) != 5 || !present() {
		t.Fatalf("the ACCEPT stayed below: %+v", east.rules)
	}
	f.must(f.Check(ctx, "east", "west"))
}

// What the comparison of the address ranges stood on changes before the rules are written.
func TestSettingsChangedDuringTheComparison(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx := t.Context()
	f.must(f.set("west", at("west")))
	block := func() { f.config("east", pgdoc.M{"config.network.blockedCidrs": []string{pools["west"]}}) }
	again := func() { f.config("east", pgdoc.M{"config.network.blockedCidrs": []string{}}) }
	late := func(context.Context) (Conflicts, error) { block(); return f.conflicts, nil }
	f.refused(f.SetGateway(ctx, "east", at("east"), late, f.store("east")), "at the same time")
	again()
	f.must(f.set("east", at("east")))
	_, err := f.Command(ctx, "east", late, f.compared)
	f.refused(err, "at the same time")
	again()
	f.waiting = block
	_, err = f.Command(ctx, "east", f.check, f.compared)
	f.refused(err, "at the same time")
	f.waiting = nil
	again()
	_, err = f.Command(ctx, "east", func(context.Context) (Conflicts, error) {
		f.config("west", pgdoc.M{"config.apiUrl": "https://192.0.2.1:8006"})
		return f.conflicts, nil
	}, f.compared)
	f.refused(err, "at the same time")
	f.unwritten("east", "changed settings")
}

// West moves its gateway, and then it cannot be compared: east's tunnel stays as Proxmox has it until it can.
func TestHeldPeerKeepsItsEndpoint(t *testing.T) {
	f := newFixture(t, "east", "west")
	ctx, east := t.Context(), f.clusters["east"]
	f.join("east", "west")
	const moved = "203.0.113.99"
	f.config("west", pgdoc.M{"config.network.peering.gateway.address": moved, "config.network.peering.gateway.port": 40000})
	f.between["east|west"] = `Location "west" could not be checked: node.`
	f.incomplete["west"] = "node"
	east.written()
	before := east.saved
	if script := f.command("east", true); strings.Contains(script, moved) || !reflect.DeepEqual(before, east.saved) {
		t.Fatalf("the held peer changed: %+v", east.saved)
	}
	f.unwritten("east", "held")
	clear(f.between)
	clear(f.incomplete)
	f.Repair(ctx) // it does not compare anything, so it takes in nothing new
	f.unwritten("east", "repair before the comparison")

	c, err := f.Command(ctx, "east", f.check, f.compared)
	f.must(err)
	if rules := east.tunnelRules("west"); len(rules) != 4 || !slices.ContainsFunc(rules, func(r pve.FirewallRule) bool { return r.Source == moved }) {
		t.Fatalf("rules after the comparison: %+v", rules)
	}
	east.written()
	f.Repair(ctx) // the saved peer has the former endpoint still
	f.unwritten("east", "repair between the command and its run")
	east.run(c.Script)
	if p := east.saved.peers[pve.PeerNodeName("west")]; p[1] != moved+":40000" {
		t.Fatalf("saved %v", p)
	}
	f.must(f.Apply(ctx, "east"))
	f.Repair(ctx)
	f.unwritten("east", "repair after the apply")
}
