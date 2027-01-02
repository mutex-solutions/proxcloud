package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/peering"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const peeringTestCIDRA = "10.30.1.0/24"

// peeringCluster speaks the Proxmox API used by the real check, reconcile and readback code.
type peeringCluster struct {
	mu                                             sync.Mutex
	vnets                                          []pve.SDNVnet
	subs                                           map[string][]pve.SDNSubnet
	rules                                          []pve.FirewallRule
	writes                                         []string
	ruleReads, vmRuleReads, failRuleRead           int
	failRead                                       string
	sdnReads, hideRules                            int // reads of the vnets; rule lists to come that are empty
	vms                                            []pve.ClusterResource
	vmRuleDelay                                    time.Duration
	away, legacy, frozen, failMarker, refuseDelete bool
	exitNodes                                      string
	simple, secondNode, offline                    bool
}

func (c *peeringCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	if c.away {
		http.Error(w, "upstream detail must stay private", http.StatusServiceUnavailable)
		return
	}
	var data any
	if r.Method == http.MethodGet {
		if path == c.failRead {
			http.Error(w, `{"errors":{"firewall":"upstream-secret"}}`, http.StatusInternalServerError)
			return
		}
		switch path {
		case "/cluster/status":
			data = []any{}
			if c.offline {
				data = []any{map[string]any{"type": "node", "name": "node", "online": 1}, map[string]any{"type": "node", "name": "second", "online": 0}}
			}
		case "/nodes/node/network", "/cluster/firewall/groups", "/cluster/firewall/aliases", "/cluster/firewall/ipset", "/nodes/node/firewall/rules", "/nodes/second/firewall/rules":
			data = []any{}
		case "/cluster/firewall/ipset/gone":
			http.Error(w, `{"errors":{"firewall":"no such IPSet 'gone' (upstream-secret)"}}`, http.StatusInternalServerError)
			return
		case "/cluster/firewall/groups/gone":
			http.Error(w, `{"errors":{"firewall":"no such security group 'gone' (upstream-secret)"}}`, http.StatusInternalServerError)
			return
		case "/cluster/resources":
			data = []pve.ClusterResource{}
			if r.URL.Query().Get("type") == "vm" {
				if c.frozen {
					data = []pve.ClusterResource{{Type: "qemu", Node: "node", VMID: 101}}
				} else if c.vms != nil {
					data = c.vms
				}
			}
		case "/cluster/firewall/options":
			data = map[string]int{"enable": 1}
		case "/nodes":
			nodes := []pve.Node{{Node: "node", Status: "online"}}
			if c.secondNode {
				nodes = append(nodes, pve.Node{Node: "second", Status: "online"})
			}
			data = nodes
		case "/nodes/node/firewall/options", "/nodes/second/firewall/options":
			flag := 1
			if c.legacy {
				flag = 0
			}
			data = map[string]int{"nftables": flag}
		case "/nodes/node/apt/versions":
			data = []any{map[string]string{"Package": "pve-manager", "CurrentState": "Installed", "Version": "9.3.1"}}
		case "/cluster/firewall/rules":
			c.ruleReads++
			if c.ruleReads == c.failRuleRead {
				http.Error(w, `{"errors":{"firewall":"upstream-secret"}}`, http.StatusServiceUnavailable)
				return
			}
			for i := range c.rules {
				c.rules[i].Pos, c.rules[i].Digest = i, "fixture"
			}
			data = c.rules
			if c.hideRules > 0 {
				c.hideRules--
				data = []pve.FirewallRule{}
			}
		case "/cluster/sdn/vnets":
			c.sdnReads++
			data = c.vnets
		case "/cluster/sdn/zones":
			data = []pve.SDNZone{{Zone: "shared", Type: "evpn", ExitNodes: c.exitNodes}}
			if c.simple {
				data = []pve.SDNZone{{Zone: "shared", Type: "simple"}}
			}
		default:
			if strings.HasPrefix(path, "/nodes/node/qemu/") && strings.HasSuffix(path, "/firewall/rules") {
				c.vmRuleReads++
				data = []pve.FirewallRule{}
				if c.frozen {
					data = []pve.FirewallRule{{Type: "group", Action: "missing", Enable: 1}}
				}
				if delay := c.vmRuleDelay; delay > 0 {
					c.mu.Unlock() // independent rule reads can overlap
					time.Sleep(delay)
					c.mu.Lock()
				}
			} else if v, ok := strings.CutPrefix(path, "/cluster/sdn/vnets/"); ok && strings.HasSuffix(v, "/subnets") {
				data = c.subs[strings.TrimSuffix(v, "/subnets")]
			} else {
				http.Error(w, path, http.StatusNotFound)
				return
			}
		}
	} else {
		switch {
		case r.Method == http.MethodPost && path == "/cluster/firewall/rules":
			_ = r.ParseForm()
			form := r.Form.Get
			enabled, _ := strconv.Atoi(form("enable"))
			if c.failMarker && strings.HasPrefix(form("comment"), "proxcloud:peering-ended:") {
				http.Error(w, "upstream detail", http.StatusBadRequest)
				return
			}
			c.rules = append([]pve.FirewallRule{{Type: form("type"), Action: form("action"), Source: form("source"), Dest: form("dest"),
				Proto: form("proto"), DPort: form("dport"), Comment: form("comment"), Enable: enabled}}, c.rules...)
			c.writes = append(c.writes, form("comment"))
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/cluster/firewall/rules/"):
			position, _ := strconv.Atoi(strings.TrimPrefix(path, "/cluster/firewall/rules/"))
			if c.refuseDelete {
				http.Error(w, "upstream detail", http.StatusBadRequest)
				return
			}
			c.writes = append(c.writes, "delete "+c.rules[position].Comment)
			c.rules = slices.Delete(c.rules, position, position+1)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/cluster/sdn/vnets/"):
			c.writes = append(c.writes, path)
			vnet, _, nested := strings.Cut(strings.TrimPrefix(path, "/cluster/sdn/vnets/"), "/")
			if !nested {
				c.vnets = slices.DeleteFunc(c.vnets, func(v pve.SDNVnet) bool { return v.Vnet == vnet })
			}
		case r.Method == http.MethodPut && path == "/cluster/sdn":
			c.writes = append(c.writes, "SDN apply")
		default:
			http.Error(w, path, http.StatusNotFound)
			return
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

type peeringFixture struct {
	*testing.T
	*Handler
	db       *pgdoc.DB
	clusters map[string]*peeringCluster
	a, b     peering.Side
}

func newPeeringFixture(t *testing.T, two bool) *peeringFixture {
	t.Helper()
	db := projectPostgresDB(t, "peerwork")
	ctx := t.Context()
	f := &peeringFixture{T: t, db: db, clusters: map[string]*peeringCluster{}, Handler: &Handler{
		svc: &Service{repo: NewRepo(db)}, cloud: cloud.NewRepo(db), peerings: peering.NewRepo(db), sdnLock: lock.New(db),
		esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("")),
	}}
	f.must(f.peerings.Ensure(ctx))
	f.must(f.cloud.Ensure(ctx))
	f.must(f.svc.repo.EnsureIndexes(ctx))
	for _, site := range []struct{ id, pool string }{{"site-a", "10.30.0.0/16"}, {"site-b", "10.40.0.0/16"}} {
		if site.id == "site-b" && !two {
			break
		}
		c := &peeringCluster{vnets: []pve.SDNVnet{}, rules: []pve.FirewallRule{}, subs: map[string][]pve.SDNSubnet{}, exitNodes: "node"}
		server := httptest.NewTLSServer(c)
		t.Cleanup(server.Close)
		f.clusters[site.id] = c
		f.must(db.C("externalService").Upsert(ctx, site.id, externalservice.ExternalService{
			Status: externalservice.StatusPublic, Type: externalservice.TypeCloud,
			Config: map[string]any{"provider": "proxmox", "apiUrl": server.URL, "tokenId": "fixture@pve!test", "insecureTls": true,
				"network": map[string]any{"defaultZone": "shared", "cidrPool": site.pool, "peering": map[string]any{"enabled": true,
					"gateway": map[string]any{"node": "node", "address": "192.0.2.10", "port": 51820}}}},
			Secret: map[string]any{"tokenSecret": "fixture"},
		}))
	}
	f.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		ps, err := pve.NewService(es.PVEConfig(), es.ID, es.PVEPoolPrefix())
		if err != nil {
			return nil, err
		}
		cfg := es.PVENetworkConfig()
		ps.ApplyGuardOff = true
		ps.Peers = func(ctx context.Context, projectID string) ([]pve.PeerGrant, error) {
			grants, err := f.peerings.Grants(ctx, es.ID, projectID)
			for i := range grants {
				grants[i].Zone = cfg.DefaultZone
				if len(grants[i].Remote) > 0 {
					grants[i].Gateway = cfg.Peering.Gateway.Node
				}
			}
			return grants, err
		}
		ps.MarkEndingPeerings = func(ctx context.Context, id string) error {
			rows, err := f.peerings.Ending(ctx, es.ID, id)
			for _, row := range rows {
				if err := ps.MarkEnded(ctx, row.ID, row.Requester.CIDRs, row.Accepter.CIDRs); err != nil {
					return err
				}
			}
			return err
		}
		return ps, nil
	})
	f.a = f.addNetwork("alpha", "site-a", "va", peeringTestCIDRA)
	if two {
		f.b = f.addNetwork("beta", "site-b", "vb", "10.40.2.0/24")
		f.SetPeerTunnel(func(context.Context, string, string) error { return nil }, nil)
	} else {
		f.b = f.addNetwork("beta", "site-a", "vb", "10.30.2.0/24")
	}
	return f
}

func (f *peeringFixture) addNetwork(project, site, vnet, cidr string) peering.Side {
	f.Helper()
	ctx := f.Context()
	f.must(f.db.C("project").Upsert(ctx, project, Project{Status: StatusEnabled, OrganizationID: "org-" + project,
		Services: []any{map[string]any{"serviceId": site}}}))
	row, err := f.cloud.Upsert(ctx, &cloud.CloudResource{Type: cloud.TypeNetwork, ExternalID: vnet, ProjectID: project, ServiceID: site,
		Data: pve.NetworkData(vnet, vnet, "shared", map[string]any{"subnets": []string{cidr}})}, nil)
	f.must(err)
	c := f.clusters[site]
	c.mu.Lock()
	c.vnets = append(c.vnets, pve.SDNVnet{Vnet: vnet, Zone: "shared", Alias: pve.VnetAlias(project, vnet)})
	c.subs[vnet] = []pve.SDNSubnet{{Subnet: "sub-" + vnet, CIDR: cidr, Gateway: strings.Replace(cidr, ".0/24", ".1", 1)}}
	c.mu.Unlock()
	f.must(f.peeringLocation(ctx, site).reconcile(ctx, project))
	return peering.Side{ProjectID: project, ServiceID: site, NetworkID: row.ID, VNet: vnet, CIDRs: []string{cidr}}
}

func (f *peeringFixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *peeringFixture) request(a, b peering.Side) peering.Peering {
	f.Helper()
	p, _, err := f.peerings.Request(f.Context(), peering.Peering{Requester: a, Accepter: b})
	f.must(err)
	return p
}

func (f *peeringFixture) activate(a, b peering.Side) peering.Peering {
	f.Helper()
	ctx, unlock, err := f.lockSDN(f.Context(), f.Context(), 0)
	f.must(err)
	defer unlock()
	plan, err := f.peeringPath(ctx, a, b)
	f.must(err)
	p := f.request(a, b)
	p, err = f.activatePeering(ctx, p.ID, plan, "owner")
	f.must(err)
	return p
}

func (f *peeringFixture) get(id string) peering.Peering {
	f.Helper()
	p, err := f.peerings.Get(f.Context(), id)
	f.must(err)
	return p
}

func (f *peeringFixture) set(table, id string, fields pgdoc.M) {
	f.Helper()
	found, err := f.db.C(table).SetByID(f.Context(), id, fields, nil)
	f.must(err)
	if !found {
		f.Fatalf("missing fixture row %s/%s", table, id)
	}
}

func (f *peeringFixture) joined(p peering.Peering, site string) bool {
	f.Helper()
	l := f.peeringLocation(f.Context(), site)
	f.must(l.err)
	joined, err := l.ps.Joined(f.Context(), p.Requester.CIDRs, p.Accepter.CIDRs)
	f.must(err)
	return joined
}

func TestPeeringListManagePermission(t *testing.T) {
	f := newPeeringFixture(t, false)
	f.policy = NewPolicy(nil) // service accounts are scoped without an organization membership lookup
	router := chi.NewRouter()
	f.peeringRoutes(router)
	for _, level := range []string{"read", "manage"} {
		t.Run(level, func(t *testing.T) {
			ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{Sub: "fixture", ProjectToken: &httpx.ProjectToken{
				ProjectID: f.a.ProjectID, Level: level, ReadRequest: true,
				ServiceAccount: &httpx.ServiceAccount{ID: "fixture", OrganizationID: "org-" + f.a.ProjectID, Level: "manage"},
			}})
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/project/"+f.a.ProjectID+"/network-peerings?networkId="+f.a.NetworkID, nil)
			router.ServeHTTP(w, r)
			var out httpx.Response[struct {
				CanManage *bool         `json:"canManage"`
				Items     []peeringView `json:"items"`
			}]
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || out.Data == nil || out.Data.Items == nil || out.Data.CanManage == nil || *out.Data.CanManage != (level == "manage") {
				t.Fatalf("unexpected list response for %s: %d %s", level, w.Code, w.Body)
			}
		})
	}
}

func TestPeeringLifecycleAndRepair(t *testing.T) {
	for _, suspended := range []string{"alpha", "beta"} {
		t.Run(suspended, func(t *testing.T) {
			f := newPeeringFixture(t, false)
			ctx := t.Context()
			c := f.clusters["site-a"]
			p := f.request(f.a, f.b)
			f.must(f.checkPeeredNetwork(ctx, f.a.ServiceID, f.a.NetworkID))
			p = f.activate(f.a, f.b)
			f.set("project", suspended, pgdoc.M{"status": StatusDisabled})
			f.must(f.SettlePeering(ctx, p.ID))
			if f.get(p.ID).AppliedAt == nil || !f.joined(p, "site-a") {
				t.Fatal("not applied with a suspended project")
			}
			str := strings.Join(append(slices.Clone(f.a.CIDRs), f.b.CIDRs...), ",")
			isPeer := func(r pve.FirewallRule) bool {
				return r.Type == "forward" && r.Action == "ACCEPT" && r.Source == str && r.Dest == str
			}
			c.mu.Lock()
			count := 0
			for _, r := range c.rules {
				if isPeer(r) && r.Comment == "proxcloud:isolation:alpha" {
					count++
				}
			}
			c.rules = slices.DeleteFunc(c.rules, isPeer)
			c.mu.Unlock()
			if count != 1 {
				t.Fatalf("want exactly one requester ACCEPT, got %d", count)
			}
			f.SweepPeerings(ctx)
			if f.get(p.ID).Problem != peering.Unconfirmed || !f.joined(p, "site-a") {
				t.Fatal("missing rule was not repaired and reported")
			}
			f.SweepPeerings(ctx)
			if f.get(p.ID).Problem != "" {
				t.Fatal("repair was not confirmed on next pass")
			}
			c.mu.Lock()
			c.legacy, c.frozen = suspended == "alpha", suspended == "beta"
			c.mu.Unlock()
			f.SweepPeerings(ctx)
			if f.get(p.ID).Problem != peering.Unconfirmed {
				t.Fatal("non-enforcing firewall appeared healthy")
			}
			_, err := f.peerings.End(ctx, p.ID)
			f.must(err)
			if err := f.SettlePeering(ctx, p.ID); err == nil || f.get(p.ID).WithdrawnAt != nil {
				t.Fatal("withdrawal confirmed without enforcement")
			}
			var conflict *httpx.HTTPError
			if err := f.checkPeeredNetwork(ctx, f.b.ServiceID, f.b.NetworkID); !errors.As(err, &conflict) || conflict.Status != 409 {
				t.Fatalf("ranges are not held: %v", err)
			}
			c.mu.Lock()
			marker := slices.Index(c.writes, "proxcloud:peering-ended:"+p.ID)
			deleted := slices.Index(c.writes, "delete proxcloud:isolation:alpha")
			c.legacy, c.frozen = false, false
			c.mu.Unlock()
			if marker < 0 || deleted <= marker || f.joined(p, "site-a") {
				t.Fatal("expected marker before ACCEPT deletion")
			}
			f.SweepPeerings(ctx)
			f.must(f.checkPeeredNetwork(ctx, f.b.ServiceID, f.b.NetworkID))
			if f.get(p.ID).WithdrawnAt == nil {
				t.Fatal("withdrawal was not confirmed after repair")
			}
			f.set("networkPeering", p.ID, pgdoc.M{"withdrawnAt": time.Now().Add(-2 * time.Minute)})
			f.SweepPeerings(ctx)
			f.get(p.ID)
			f.set("networkPeering", p.ID, pgdoc.M{"withdrawnAt": time.Now().Add(-4 * time.Minute)})
			f.SweepPeerings(ctx)
			if _, err := f.peerings.Get(ctx, p.ID); !errors.Is(err, peering.ErrNotFound) {
				t.Fatalf("ended row retained: %v", err)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if !slices.Contains(c.writes, "delete proxcloud:peering-ended:"+p.ID) || slices.Contains(c.writes, "SDN apply") {
				t.Fatal("cleanup did not remove the marker without applying SDN")
			}
		})
	}
}

func TestPeeringWithdrawalWithOperatorRule(t *testing.T) {
	f := newPeeringFixture(t, false)
	ctx := t.Context()
	c := f.clusters[f.a.ServiceID]
	// The alias list is unavailable, but the destination rules out both networks.
	rule := pve.FirewallRule{Type: "forward", Action: "ACCEPT", Enable: 1, Source: "dc/office", Dest: "192.0.2.10"}
	c.rules = append(c.rules, rule)
	p := f.activate(f.a, f.b)
	f.must(f.SettlePeering(ctx, p.ID))
	_, err := f.peerings.End(ctx, p.ID)
	f.must(err)

	// Changes after acceptance still block withdrawal. Report the current position, not the rule contents.
	for _, source := range []string{"dc/office", ""} {
		c.mu.Lock()
		last := &c.rules[len(c.rules)-1]
		last.Source, last.Dest = source, ""
		c.mu.Unlock()
		f.SweepPeerings(ctx)
		row := f.get(p.ID)
		c.mu.Lock()
		position := len(c.rules) - 1
		c.mu.Unlock()
		if row.WithdrawnAt != nil || !strings.Contains(row.LastError, "position "+strconv.Itoa(position)) || strings.Contains(row.LastError, "office") {
			t.Fatalf("withdrawal not safely held: %+v", row)
		}
	}
	c.mu.Lock()
	c.rules[len(c.rules)-1] = rule
	c.mu.Unlock()
	f.SweepPeerings(ctx)
	if row := f.get(p.ID); row.WithdrawnAt == nil || row.LastError != "" {
		t.Fatalf("withdrawal did not recover with an unrelated rule: %+v", row)
	}
	f.must(f.checkPeeredNetwork(ctx, f.a.ServiceID, f.a.NetworkID))
}

func TestPeeringSettlesAtLargeLocation(t *testing.T) {
	f := newPeeringFixture(t, false)
	ctx := t.Context()
	p := f.activate(f.a, f.b)
	c := f.clusters[f.a.ServiceID]
	// A serial scan takes over 40 seconds, exceeding the per-location budget.
	const vmCount = 800
	c.mu.Lock()
	c.vmRuleDelay = 50 * time.Millisecond
	for i := range vmCount {
		c.vms = append(c.vms, pve.ClusterResource{Type: "qemu", Node: "node", VMID: 100 + i})
	}
	c.mu.Unlock()

	f.must(f.SettlePeering(ctx, p.ID))
	if f.get(p.ID).AppliedAt == nil {
		t.Fatal("peering application was not confirmed")
	}
	_, err := f.peerings.End(ctx, p.ID)
	f.must(err)
	f.must(f.SettlePeering(ctx, p.ID))
	if f.get(p.ID).WithdrawnAt == nil {
		t.Fatal("peering withdrawal was not confirmed")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vmRuleReads != 2*vmCount {
		t.Fatalf("want one full VM firewall scan per settle, got %d rule reads", c.vmRuleReads)
	}
}

func TestPeeringTeardownConfirmsWithdrawalBeforeRangeReuse(t *testing.T) {
	f := newPeeringFixture(t, false)
	ctx := t.Context()
	p := f.activate(f.a, f.b)
	f.must(f.SettlePeering(ctx, p.ID))
	ps := f.peeringLocation(ctx, f.a.ServiceID).ps
	f.must(f.pveTeardownNetworks(ctx, ps, f.a.ServiceID, f.a.ProjectID))
	withdrawnBeforeReuse := f.get(p.ID).WithdrawnAt != nil

	// Once beta reuses alpha's range, its normal intra-project ACCEPT joins the old ranges.
	f.addNetwork(f.b.ProjectID, f.b.ServiceID, "vc", f.a.CIDRs[0])
	if !f.joined(p, f.b.ServiceID) {
		t.Fatal("the surviving project's own rule should connect its old and newly assigned ranges")
	}
	f.SweepPeerings(ctx)
	if !withdrawnBeforeReuse || f.get(p.ID).WithdrawnAt == nil {
		t.Fatal("teardown did not confirm withdrawal before the released range was reused")
	}
	f.must(f.checkPeeredNetwork(ctx, f.b.ServiceID, f.b.NetworkID))
}

func TestPeeringActivationRechecksRows(t *testing.T) {
	for _, tc := range []struct {
		name, table, id, field string
		value                  any
	}{
		{"pool change", "externalService", "site-a", "config.network.cidrPool", "10.50.0.0/16"},
		{"switch off", "externalService", "site-a", "config.network.peering.enabled", false},
		{"credential change", "externalService", "site-a", "secret.tokenSecret", "new-test-token"},
		{"suspension", "project", "alpha", "status", StatusDisabled},
		{"transfer", "project", "beta", "organizationId", "new-org"},
		{"deletion", "project", "beta", "status", StatusDeleteInProgress},
		{"detached", "project", "alpha", "services", []any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPeeringFixture(t, false)
			ctx, unlock, err := f.lockSDN(t.Context(), t.Context(), 0)
			f.must(err)
			defer unlock()
			plan, err := f.peeringPath(ctx, f.a, f.b)
			f.must(err)
			p := f.request(f.a, f.b)
			// The change wins after the live check but before the transactional recheck.
			f.set(tc.table, tc.id, pgdoc.M{tc.field: tc.value})
			_, err = f.activatePeering(ctx, p.ID, plan, "owner")
			var conflict *httpx.HTTPError
			if !errors.As(err, &conflict) || conflict.Status != 409 || f.get(p.ID).State != peering.Pending {
				t.Fatalf("stale plan activated: %v", err)
			}
		})
	}
}

func TestPeeringTeardownClosesReachableLocation(t *testing.T) {
	f := newPeeringFixture(t, true)
	ctx := t.Context()
	p := f.activate(f.a, f.b)
	f.must(f.SettlePeering(ctx, p.ID))
	a, b := f.clusters["site-a"], f.clusters["site-b"]
	b.mu.Lock()
	b.away = true
	b.mu.Unlock()
	a.mu.Lock()
	a.failMarker = true
	a.mu.Unlock()
	ps := f.peeringLocation(ctx, "site-a").ps
	if err := f.pveTeardownNetworks(ctx, ps, "site-a", "alpha"); err == nil || !f.joined(p, "site-a") {
		t.Fatal("teardown went ahead without writing the cleanup marker")
	}
	a.mu.Lock()
	a.failMarker = false
	a.mu.Unlock()
	f.must(f.pveTeardownNetworks(ctx, ps, "site-a", "alpha"))
	a.mu.Lock()
	deletedRule := slices.Index(a.writes, "delete proxcloud:isolation:alpha")
	deletedNetwork := slices.Index(a.writes, "/cluster/sdn/vnets/va")
	a.mu.Unlock()
	if deletedRule < 0 || deletedNetwork <= deletedRule || f.joined(p, "site-a") || f.get(p.ID).WithdrawnAt != nil {
		t.Fatal("local rule was not withdrawn before deleting the network, or remote absence was assumed")
	}
	f.SweepPeerings(ctx)
	if row := f.get(p.ID); row.WithdrawnAt != nil || row.Problem != peering.Unconfirmed || strings.Contains(row.LastError, "upstream detail") {
		t.Fatalf("unreachable location was not safely reported: %+v", row)
	}
	b.mu.Lock()
	b.away = false
	b.mu.Unlock()
	_, err := f.db.C("project").DeleteByID(ctx, "alpha")
	f.must(err)
	// Two replicas can sweep the same row; each must reread it after acquiring the SDN lock.
	var wg sync.WaitGroup
	wg.Go(func() { f.SweepPeerings(ctx) })
	wg.Go(func() { f.SweepPeerings(ctx) })
	wg.Wait()
	if f.get(p.ID).WithdrawnAt == nil || f.joined(p, "site-b") {
		t.Fatal("withdrawal did not resume after the remote site returned")
	}
}

func TestPeeringSweepYieldsAndSkipsUnreachableLocation(t *testing.T) {
	f := newPeeringFixture(t, true)
	ctx := t.Context()
	other := f.addNetwork("gamma", "site-a", "vc", "10.30.3.0/24")
	rows := []peering.Peering{f.activate(f.a, f.b), f.activate(other, f.b)}
	for _, p := range rows {
		f.must(f.SettlePeering(ctx, p.ID))
	}
	for _, p := range rows {
		_, err := f.peerings.End(ctx, p.ID)
		f.must(err)
	}
	started := make(chan struct{})
	var calls atomic.Int32
	away := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			time.Sleep(100 * time.Millisecond) // another request starts waiting under the first row's lock
		}
		http.Error(w, "private upstream detail", http.StatusServiceUnavailable)
	}))
	defer away.Close()
	f.set("externalService", "site-b", pgdoc.M{"config.apiUrl": away.URL})
	done := make(chan struct{})
	go func() { defer close(done); f.SweepPeerings(ctx) }()
	select {
	case <-started:
	case <-done:
		t.Fatal("sweep did not try the remote location")
	}
	_, unlock, err := f.lockSDN(ctx, ctx, SDNRequestWait)
	f.must(err)
	if f.get(rows[0].ID).Problem == f.get(rows[1].ID).Problem {
		t.Error("another network change did not get a turn between removals")
	}
	unlock()
	<-done
	if calls.Load() != 1 {
		t.Errorf("unavailable location contacted %d times", calls.Load())
	}
	for _, p := range rows {
		if row := f.get(p.ID); row.Problem != peering.Unconfirmed || row.WithdrawnAt != nil || f.joined(p, "site-a") {
			t.Fatal("expected local removal but no confirmation of remote withdrawal")
		}
	}
}

// An outage found without the lock counts for the other peerings of the pass, and the next pass needs no lock for it.
func TestPeeringSweepLooksOnceAtUnreachableLocation(t *testing.T) {
	f := newPeeringFixture(t, true)
	ctx := t.Context()
	other := f.addNetwork("gamma", "site-a", "vc", "10.30.3.0/24")
	rows := []peering.Peering{f.activate(f.a, f.b), f.activate(other, f.b)}
	for _, p := range rows {
		f.must(f.SettlePeering(ctx, p.ID))
	}
	var calls atomic.Int32
	away := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "private upstream detail", http.StatusServiceUnavailable)
	}))
	defer away.Close()
	f.set("externalService", "site-b", pgdoc.M{"config.apiUrl": away.URL})
	f.SweepPeerings(ctx)
	_, unlock, err := f.lockSDN(ctx, ctx, 0)
	f.must(err)
	defer unlock()
	start := time.Now()
	f.SweepPeerings(ctx)
	if took := time.Since(start); calls.Load() != 2 || took >= SDNRequestWait {
		t.Errorf("two passes contacted the location %d times, the second took %s", calls.Load(), took)
	}
	for _, p := range rows {
		if row := f.get(p.ID); row.State != peering.Active || row.Problem != peering.Unconfirmed || !strings.Contains(row.LastError, errPeeringUnavailable.Error()) {
			t.Errorf("outage not recorded: %+v", row)
		}
	}
}

func TestPeeringIsolationDiagnostic(t *testing.T) {
	f := newPeeringFixture(t, false)
	ctx := t.Context()
	p := f.activate(f.a, f.b)
	c := f.clusters[f.a.ServiceID]
	c.mu.Lock()
	c.offline = true
	c.mu.Unlock()
	const why = "did not report its networks"
	_, err := f.peeringPath(ctx, f.a, f.b)
	var conflict *httpx.HTTPError
	if !errors.As(err, &conflict) || conflict.Status != 409 || conflict.Cause == nil || !strings.Contains(conflict.Cause.Error(), why) || strings.Contains(conflict.Msg, why) {
		t.Errorf("isolation refusal must carry the reason only in its cause: %+v", conflict)
	}
	var logs strings.Builder
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	if err := f.SettlePeering(ctx, p.ID); err == nil || !strings.Contains(logs.String(), why) || strings.Contains(f.get(p.ID).LastError, why) {
		t.Error("settlement must log the isolation failure without copying it to peering state")
	}
}

func TestPeeringAcceptFirewallRefusals(t *testing.T) {
	f := newPeeringFixture(t, false)
	f.policy = NewPolicy(nil)
	f.audit = audit.NewService(audit.NewRepo(f.db), nil)
	f.orgSvc = org.NewService(org.NewRepo(f.db), nil, nil)
	f.must(f.db.C("organization").Ensure(t.Context()))
	pending := f.request(f.a, f.b)
	router := chi.NewRouter()
	f.peeringRoutes(router)
	ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{Sub: "fixture", ProjectToken: &httpx.ProjectToken{
		ProjectID: f.b.ProjectID, Level: "manage",
		ServiceAccount: &httpx.ServiceAccount{ID: "fixture", OrganizationID: "org-" + f.b.ProjectID, Level: "manage"},
	}})
	body, err := json.Marshal(peeringConsent{LocalNetworkID: f.b.NetworkID, LocalCIDRs: f.b.CIDRs, PeerNetworkID: f.a.NetworkID, PeerCIDRs: f.a.CIDRs})
	f.must(err)
	accept := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost,
			"/project/"+f.b.ProjectID+"/network-peerings/"+pending.ID+"/accept", bytes.NewReader(body)))
		return w
	}
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	cluster := f.clusters[f.a.ServiceID]
	forward := pve.FirewallRule{Type: "forward", Action: "ACCEPT", Enable: 1, Proto: "icmp", Comment: "private-rule-comment"}
	alias, set, missingSet := forward, forward, forward
	alias.Source, set.Source, missingSet.Source = "dc/office", "+dc/office", "+dc/gone"
	for _, tc := range []struct {
		name, path, reason string
		rule               pve.FirewallRule
		read, status       int
	}{
		{"broad ICMP", "", "still connects the networks", forward, 0, 409},
		{"missing alias", "", "could not resolve the addresses", alias, 0, 409},
		{"missing IP set", "", "could not resolve the addresses", missingSet, 0, 409},
		{"missing group", "", "missing group of datacenter firewall rule", pve.FirewallRule{Type: "group", Action: "gone", Enable: 1}, 0, 409},
		{"isolation rule list read", "", "rule list", forward, 1, 503},
		{"separation rule list read", "", "rule list", forward, 2, 503},
		{"group read", "/cluster/firewall/groups/office", "group of datacenter firewall rule at position", pve.FirewallRule{Type: "group", Action: "office", Enable: 1}, 0, 503},
		{"alias read", "/cluster/firewall/aliases", "alias list", alias, 0, 503},
		{"IP set read", "/cluster/firewall/ipset/office", "IP set entries", set, 0, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster.mu.Lock()
			pos, writes := len(cluster.rules), len(cluster.writes)
			cluster.rules = append(cluster.rules, tc.rule)
			cluster.failRead, cluster.failRuleRead = tc.path, cluster.ruleReads+tc.read
			cluster.mu.Unlock()
			log.Reset()
			w := accept()
			customer := "Ask your provider"
			if tc.status == 503 {
				customer = "Try again in a moment"
			}
			if w.Code != tc.status || !strings.Contains(w.Body.String(), customer) || strings.Contains(w.Body.String(), "position") {
				t.Errorf("accept: %d %s, want %d and %q", w.Code, w.Body, tc.status, customer)
			}
			if got := log.String(); !strings.Contains(got, "serviceId="+f.a.ServiceID) || !strings.Contains(got, tc.reason) ||
				tc.status == 409 && !strings.Contains(got, "position "+strconv.Itoa(pos)) {
				t.Errorf("operator log: %s", got)
			}
			for _, private := range []string{"private-rule-comment", "upstream-secret"} {
				if strings.Contains(log.String(), private) || strings.Contains(w.Body.String(), private) {
					t.Error("firewall refusal exposed private details")
				}
			}
			cluster.mu.Lock()
			defer cluster.mu.Unlock()
			cluster.rules, cluster.failRead = cluster.rules[:pos], ""
			if len(cluster.writes) != writes || f.get(pending.ID).State != peering.Pending {
				t.Error("a refused request changed firewall rules or state")
			}
		})
	}
	if w := accept(); w.Code != http.StatusOK || f.get(pending.ID).State != peering.Active {
		t.Fatalf("accept after recovery: %d %s", w.Code, w.Body)
	}
}

func TestPeeringPathRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		two           bool
		change        func(*peeringFixture)
	}{
		{"same project", "Already connected", false, func(f *peeringFixture) { f.b = f.addNetwork("alpha", "site-a", "vc", "10.30.3.0/24") }},
		{"provider disabled", "not enabled", false, func(f *peeringFixture) {
			f.set("externalService", "site-a", pgdoc.M{"status": externalservice.StatusDisabled})
		}},
		{"switch off", "not enabled", false, func(f *peeringFixture) {
			f.set("externalService", "site-a", pgdoc.M{"config.network.peering.enabled": false})
		}},
		{"pool missing", "address pool", false, func(f *peeringFixture) { f.set("externalService", "site-a", pgdoc.M{"config.network.cidrPool": ""}) }},
		{"isolated projects", "shared isolation", false, func(f *peeringFixture) {
			f.set("externalService", "site-a", pgdoc.M{"config.network.isolation": pve.IsolationEVPN})
		}},
		{"isolation rules missing", "confirm its network isolation", false, func(f *peeringFixture) { f.clusters["site-a"].rules = []pve.FirewallRule{} }},
		{"broad ICMP rule", "end the connection", false, func(f *peeringFixture) {
			c := f.clusters["site-a"]
			c.rules = append(c.rules, pve.FirewallRule{Type: "forward", Action: "ACCEPT", Enable: 1, Proto: "icmp"})
		}},
		{"unknown alias at other location", "end the connection", true, func(f *peeringFixture) {
			c := f.clusters["site-b"]
			c.rules = append(c.rules, pve.FirewallRule{Type: "forward", Action: "ACCEPT", Enable: 1, Source: "dc/office"})
		}},
		{"legacy firewall", "firewall rules are enforced", false, func(f *peeringFixture) { f.clusters["site-a"].legacy = true }},
		{"missing security group", "firewall rules are enforced", false, func(f *peeringFixture) { f.clusters["site-a"].frozen = true }},
		{"pending network", "waiting for an apply", false, func(f *peeringFixture) { f.clusters["site-a"].vnets[1].State = "changed" }},
		{"different default zone", "default zone", false, func(f *peeringFixture) {
			f.set("externalService", "site-a", pgdoc.M{"config.network.defaultZone": "another"})
		}},
		{"live range mismatch", "address ranges changed", false, func(f *peeringFixture) {
			f.set("cloudResource", f.b.NetworkID, pgdoc.M{"data.network.subnets": []string{"10.30.9.0/24"}})
		}},
		{"simple zone with a closed second node", "exactly one node", false, func(f *peeringFixture) {
			f.clusters["site-a"].simple, f.clusters["site-a"].secondNode = true, true
			f.esSvc.ClosedNodes = func(context.Context, string) ([]string, error) { return []string{"second"}, nil }
		}},
		{"overlapping networks", "ranges overlap", false, func(f *peeringFixture) { f.b = f.addNetwork("gamma", "site-a", "vc", peeringTestCIDRA) }},
		{"out of pool", "inside its location's pool", true, func(f *peeringFixture) { f.b = f.addNetwork("beta", "site-b", "vc", "10.50.9.0/24") }},
		{"gateway missing", "locations are not connected", true, func(f *peeringFixture) {
			f.set("externalService", "site-b", pgdoc.M{"config.network.peering.gateway": nil})
		}},
		{"gateway draining", "locations are not connected", true, func(f *peeringFixture) {
			f.set("externalService", "site-b", pgdoc.M{"config.network.peering.gateway.draining": true})
		}},
		{"tunnel unavailable", "locations are not connected", true, func(f *peeringFixture) { f.SetPeerTunnel(nil, nil) }},
		{"tunnel quiet", "No answer between", true, func(f *peeringFixture) {
			f.SetPeerTunnel(func(context.Context, string, string) error {
				return peeringConflict("No answer between these locations now")
			}, nil)
		}},
		{"tunnel check failed", "locations are not connected", true, func(f *peeringFixture) {
			f.SetPeerTunnel(func(context.Context, string, string) error { return errors.New("upstream detail") }, nil)
		}},
		{"one project, tunnel quiet", "No answer between", true, func(f *peeringFixture) {
			f.b = f.addNetwork("alpha", "site-b", "vc", "10.40.3.0/24")
			f.set("project", "alpha", pgdoc.M{"services": []any{map[string]any{"serviceId": "site-a"}, map[string]any{"serviceId": "site-b"}}})
			f.SetPeerTunnel(func(context.Context, string, string) error {
				return peeringConflict("No answer between these locations now")
			}, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPeeringFixture(t, tc.two)
			tc.change(f)
			ctx, unlock, err := f.lockSDN(t.Context(), t.Context(), 0)
			f.must(err)
			defer unlock()
			_, err = f.peeringPath(ctx, f.a, f.b)
			var conflict *httpx.HTTPError
			if !errors.As(err, &conflict) || conflict.Status != 409 || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("want conflict about %q: %v", tc.message, err)
			}
			if tc.name == "legacy firewall" && (conflict.Cause == nil || !strings.Contains(conflict.Cause.Error(), "legacy iptables")) {
				t.Error("firewall refusal lost its cause")
			}
		})
	}
}

// Two networks of one project at two locations use the tunnel like those of two projects.
func TestPeeringOneProjectTwoLocations(t *testing.T) {
	f := newPeeringFixture(t, true)
	b := f.addNetwork("alpha", "site-b", "vc", "10.40.3.0/24")
	f.set("project", "alpha", pgdoc.M{"services": []any{map[string]any{"serviceId": "site-a"}, map[string]any{"serviceId": "site-b"}}})
	p := f.activate(f.a, b)
	f.must(f.SettlePeering(t.Context(), p.ID))
	if !f.joined(p, "site-a") || !f.joined(p, "site-b") || f.get(p.ID).AppliedAt == nil {
		t.Fatalf("not connected at both: %+v", f.get(p.ID))
	}
}

func TestPeeringSweepExpiryAndDrift(t *testing.T) {
	f := newPeeringFixture(t, false)
	ctx := t.Context()
	p := f.activate(f.a, f.b)
	f.must(f.SettlePeering(ctx, p.ID))
	other := f.addNetwork("gamma", "site-a", "vc", "10.30.3.0/24")
	pending := f.request(f.a, other)
	f.set("networkPeering", pending.ID, pgdoc.M{"expiresAt": time.Now().Add(-time.Minute)})
	c := f.clusters["site-a"]
	c.mu.Lock()
	c.away = true
	c.mu.Unlock()
	f.SweepPeerings(ctx)
	if row := f.get(p.ID); row.State != peering.Active || row.Problem != peering.Unconfirmed {
		t.Fatalf("read failure did not leave the peering active and unconfirmed: %+v", row)
	}
	if _, err := f.peerings.Get(ctx, pending.ID); !errors.Is(err, peering.ErrNotFound) {
		t.Fatalf("expired pending request retained: %v", err)
	}
	c.mu.Lock()
	c.away = false
	c.mu.Unlock()
	f.set("cloudResource", f.b.NetworkID, pgdoc.M{"data.network.subnets": []string{"10.30.22.0/24"}})
	f.SweepPeerings(ctx)
	if f.get(p.ID).WithdrawnAt == nil || f.joined(p, "site-a") {
		t.Fatal("a changed network row did not end the peering")
	}
}

func TestPeeringGuardAndCrashBeforeMarker(t *testing.T) {
	f := newPeeringFixture(t, false)
	ctx := t.Context()
	p := f.activate(f.a, f.b)
	f.must(f.SettlePeering(ctx, p.ID))
	row, err := f.cloud.FindByID(ctx, f.a.NetworkID)
	f.must(err)
	project, err := f.svc.repo.FindByID(ctx, f.a.ProjectID)
	f.must(err)
	es, err := f.esSvc.Get(ctx, f.a.ServiceID)
	f.must(err)
	f.audit = audit.NewService(audit.NewRepo(f.db), nil)
	for _, action := range []string{"DELETE", "ADD_SUBNET", "REMOVE_SUBNET", "SET_SNAT"} {
		w := httptest.NewRecorder()
		if action == "DELETE" {
			f.pveDeleteNetwork(ctx, w, es, project, row)
		} else {
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
			f.pveSubnetAction(ctx, w, r, &user.User{}, project, es, row, action, map[string]any{"cidr": peeringTestCIDRA, "snat": false})
		}
		if action == "SET_SNAT" && w.Code != 200 || action != "SET_SNAT" && (w.Code != 409 || !strings.Contains(w.Body.String(), p.ID)) {
			t.Fatalf("%s: %d %s", action, w.Code, w.Body.String())
		}
	}
	work, unlock, err := f.lockSDN(ctx, ctx, 0)
	f.must(err)
	defer unlock()
	_, err = f.peerings.End(work, p.ID)
	f.must(err)
	if err := f.withPeeringLock(ctx, p.ID, 0, func(ctx context.Context, row peering.Peering) error {
		return f.settlePeering(ctx, row, nil)
	}); !errors.Is(err, errNetworkBusy) {
		t.Fatalf("settled without the SDN lock: %v", err)
	}
	c := f.clusters["site-a"]
	c.mu.Lock()
	c.refuseDelete = true
	c.mu.Unlock()
	// Ordinary isolation sync runs before the peering worker resumes after a crash.
	l := f.peeringLocation(work, f.a.ServiceID)
	if l.reconcile(work, f.a.ProjectID) == nil || !f.joined(p, f.a.ServiceID) {
		t.Fatal("failed ACCEPT deletion was treated as success")
	}
	c.mu.Lock()
	c.refuseDelete = false
	c.mu.Unlock()
	f.must(l.reconcile(work, f.a.ProjectID))
	c.mu.Lock()
	defer c.mu.Unlock()
	marker := slices.Index(c.writes, "proxcloud:peering-ended:"+p.ID)
	deletion := slices.Index(c.writes, "delete proxcloud:isolation:alpha")
	if marker < 0 || deletion <= marker {
		t.Fatal("ordinary reconcile removed the ACCEPT without first writing a cleanup marker")
	}
}

func TestPeeringSweepChecksTunnelAndReusesRuleList(t *testing.T) {
	f := newPeeringFixture(t, true)
	ctx := t.Context()
	one := f.activate(f.a, f.b)
	local := f.addNetwork("gamma", "site-a", "vc", "10.30.3.0/24")
	two := f.activate(local, f.b)
	f.must(f.SettlePeering(ctx, one.ID))
	f.must(f.SettlePeering(ctx, two.ID))
	for _, c := range f.clusters {
		c.mu.Lock()
		c.ruleReads = 0
		c.mu.Unlock()
	}
	repaired, looks := false, 0
	f.SetPeerTunnel(func(context.Context, string, string) error {
		looks++
		if !repaired {
			t.Error("tunnel check ran before its repair")
		}
		return errors.New("upstream tunnel detail")
	}, func(context.Context) { repaired = true })
	f.SweepPeerings(ctx)
	if looks != 1 {
		t.Fatalf("%d live looks at one tunnel in one pass", looks)
	}
	for _, p := range []peering.Peering{one, two} {
		if row := f.get(p.ID); row.Problem != peering.TunnelDown || strings.Contains(row.LastError, "upstream tunnel detail") {
			t.Fatalf("tunnel failure was not safely reported: %+v", row)
		}
	}
	for id, c := range f.clusters {
		c.mu.Lock()
		reads := c.ruleReads
		c.mu.Unlock()
		if reads != 1 {
			t.Fatalf("%s cluster rules read %d times in one pass", id, reads)
		}
	}
	f.SetPeerTunnel(func(context.Context, string, string) error { return nil }, nil)
	f.SweepPeerings(ctx)
	if f.get(one.ID).Problem != "" {
		t.Fatal("tunnel recovery did not clear the problem")
	}
	c := f.clusters["site-a"]
	c.mu.Lock()
	c.exitNodes = "node,another"
	c.mu.Unlock()
	f.SweepPeerings(ctx)
	if f.joined(one, "site-a") || f.get(one.ID).Problem != peering.Unconfirmed {
		t.Fatal("old ACCEPT remained after the location added another exit node")
	}
}

// Healthy peerings hold up no other network change, and the lists of the site are read once for all of them.
func TestPeeringSweepLooksWithoutTheLock(t *testing.T) {
	f := newPeeringFixture(t, false)
	ctx := t.Context()
	rows := []peering.Peering{f.activate(f.a, f.b)}
	for i, project := range []string{"gamma", "delta"} {
		rows = append(rows, f.activate(f.addNetwork(project, "site-a", "v"+project[:1], "10.30."+strconv.Itoa(i+3)+".0/24"), f.b))
	}
	for _, p := range rows {
		f.must(f.SettlePeering(ctx, p.ID))
	}
	c := f.clusters["site-a"]
	c.mu.Lock()
	c.sdnReads, c.ruleReads, c.writes = 0, 0, nil
	c.mu.Unlock()
	_, unlock, err := f.lockSDN(ctx, ctx, 0)
	f.must(err)
	start := time.Now()
	f.SweepPeerings(ctx)
	if took := time.Since(start); took >= SDNRequestWait {
		t.Errorf("the sweep waited %s for the lock", took)
	}
	c.mu.Lock()
	if c.sdnReads != 1 || c.ruleReads != 1 || len(c.writes) != 0 {
		t.Errorf("%d reads of the networks, %d of the rules, writes %v", c.sdnReads, c.ruleReads, c.writes)
	}
	c.rules = []pve.FirewallRule{}
	c.mu.Unlock()
	// What differs waits for the lock.
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	f.SweepPeerings(short)
	c.mu.Lock()
	if len(c.writes) != 0 {
		t.Errorf("repaired without the lock: %v", c.writes)
	}
	c.mu.Unlock()
	unlock()
	f.SweepPeerings(ctx)
	for _, p := range rows {
		if !f.joined(p, "site-a") {
			t.Errorf("peering %s was not repaired", p.ID)
		}
	}
}

// The look without the lock can fall into another change of the rules. Only what still differs under the lock is a problem.
func TestPeeringSweepLooksAgainUnderTheLock(t *testing.T) {
	f := newPeeringFixture(t, false)
	ctx := t.Context()
	p := f.activate(f.a, f.b)
	f.must(f.SettlePeering(ctx, p.ID))
	c := f.clusters["site-a"]
	c.mu.Lock()
	c.hideRules, c.writes = 1, nil
	c.mu.Unlock()
	f.SweepPeerings(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if row := f.get(p.ID); row.Problem != "" || row.State != peering.Active || c.hideRules != 0 || len(c.writes) != 0 {
		t.Errorf("a rule list of a moment marked or changed the peering: %+v, writes %v", row, c.writes)
	}
}

// A simple zone routes on one node only. A second node of the cluster ends the path that was agreed, and its removal
// brings it back. A node that is enrolled but not open for servers yet counts too.
func TestPeeringSweepSecondNodeOfSimpleZone(t *testing.T) {
	for name, closed := range map[string][]string{"open": nil, "closed for servers": {"second"}} {
		t.Run(name, func(t *testing.T) { testPeeringSweepSecondNode(t, closed) })
	}
}

func testPeeringSweepSecondNode(t *testing.T, closed []string) {
	f := newPeeringFixture(t, false)
	f.esSvc.ClosedNodes = func(context.Context, string) ([]string, error) { return closed, nil }
	ctx := t.Context()
	c := f.clusters["site-a"]
	change := func(second bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.simple, c.secondNode = true, second
	}
	change(false)
	p := f.activate(f.a, f.b)
	f.must(f.SettlePeering(ctx, p.ID))
	for _, second := range []bool{false, true, false} {
		change(second)
		f.SweepPeerings(ctx)
		f.SweepPeerings(ctx) // the first one repairs, the second one sees it
		want := map[bool]string{false: "connected", true: peering.Unconfirmed}[second]
		if got := peeringStatus(f.get(p.ID)); got != want || f.joined(p, "site-a") == second {
			t.Fatalf("second node %v: status %s, want %s, ACCEPT %v", second, got, want, f.joined(p, "site-a"))
		}
	}
}

// The tunnel can go down between the acceptance and the first settlement that succeeds.
func TestPeeringSettlementChecksTunnel(t *testing.T) {
	for name, settle := range map[string]func(*peeringFixture, string){
		"request": func(f *peeringFixture, id string) {
			if f.SettlePeering(f.Context(), id) == nil {
				f.Error("settled without a word about the tunnel")
			}
		},
		"sweep": func(f *peeringFixture, _ string) { f.SweepPeerings(f.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPeeringFixture(t, true)
			p := f.activate(f.a, f.b)
			f.SetPeerTunnel(func(context.Context, string, string) error {
				if got := peeringStatus(f.get(p.ID)); got != "connecting" {
					t.Errorf("status %s before the tunnel was checked", got)
				}
				return errors.New("upstream tunnel detail")
			}, nil)
			settle(f, p.ID)
			row := f.get(p.ID)
			if peeringStatus(row) != peering.TunnelDown || !f.joined(p, "site-a") || !f.joined(p, "site-b") || strings.Contains(row.LastError, "upstream") {
				t.Fatalf("applied rules without a tunnel: %+v", row)
			}
			f.SetPeerTunnel(func(context.Context, string, string) error { return nil }, nil)
			f.SweepPeerings(t.Context())
			if got := peeringStatus(f.get(p.ID)); got != "connected" {
				t.Fatalf("status %s after the tunnel came back", got)
			}
		})
	}
}
