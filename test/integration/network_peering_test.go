//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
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
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	peerA       = "/project/alpha/network-peerings"
	peerB       = "/project/beta/network-peerings"
	peerC       = "/project/gamma/network-peerings"
	peerAsk     = `{"networkId":"net-a","peerProjectId":"beta","peerNetworkId":"net-b"}`
	peerAskBack = `{"networkId":"net-b","peerProjectId":"alpha","peerNetworkId":"net-a"}`
	peerConsent = `{"localNetworkId":"net-b","localCidrs":["192.0.2.64/26"],"peerNetworkId":"net-a","peerCidrs":["192.0.2.0/26"]}`
)

type peerAPI struct {
	*authzFixture
	site *sdnSite
	ps   *pve.Service
	rows *peering.Repo
}

func newPeerAPI(t *testing.T) *peerAPI {
	t.Helper()
	ctx := t.Context()
	f := &peerAPI{authzFixture: newAuthzFixture(t), site: &sdnSite{subnets: map[string][]map[string]any{}}}
	f.rows = peering.NewRepo(f.db)
	if err := f.rows.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	first := f.org("First", map[string]string{"ann": rbac.RoleOwner, "both": rbac.RoleAdmin})
	second := f.org("Second", map[string]string{"bob": rbac.RoleOwner, "both": rbac.RoleAdmin, "reader": "LOOK"})
	if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: second, Name: "LOOK", Permissions: []string{rbac.ProjectCloudResourceRead}}); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"alpha", "beta", "gamma"} {
		organization := second
		if i == 0 {
			organization = first
		}
		mustInsert(t, f.db, "project", pgdoc.M{"_id": id, "name": id + " project", "status": project.StatusEnabled, "organizationId": organization,
			"memberships": []pgdoc.M{{"sub": "reader", "role": project.RoleMember}}, "services": []pgdoc.M{{"serviceId": "site"}}})
		vnet := string(rune('a' + i))
		f.site.vnets = append(f.site.vnets, map[string]any{"vnet": vnet, "zone": "pcm0", "alias": pve.VnetAlias(id, vnet)})
		mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "net-" + vnet, "type": cloud.TypeNetwork, "externalId": vnet, "projectId": id,
			"serviceId": "site", "data": pve.NetworkData(vnet, "network "+vnet, "pcm0", nil)})
		f.addSubnet(vnet, i*64)
	}
	// The existing SDN stub does not retain cluster rule writes. Keep them for real isolation checks and settlement.
	rules := []pve.FirewallRule{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/api2/json/cluster/firewall/rules")
		if !ok {
			f.site.ServeHTTP(w, r)
			return
		}
		f.site.mu.Lock()
		defer f.site.mu.Unlock()
		switch r.Method {
		case "GET":
			for i := range rules {
				rules[i].Pos, rules[i].Digest = i, "fixture"
			}
		case "POST":
			if f.site.noRules {
				http.Error(w, "upstream detail", 500)
				return
			}
			get := r.FormValue
			enabled, _ := strconv.Atoi(get("enable"))
			rules = append([]pve.FirewallRule{{Type: get("type"), Action: get("action"), Source: get("source"), Dest: get("dest"),
				Comment: get("comment"), Enable: enabled, Proto: get("proto"), DPort: get("dport")}}, rules...)
		case "DELETE":
			i, _ := strconv.Atoi(strings.TrimPrefix(path, "/"))
			rules = slices.Delete(rules, i, i+1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": rules})
	}))
	t.Cleanup(srv.Close)
	const pool = "192.0.2.0/24"
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "site", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "proxmox", "network": pgdoc.M{"defaultZone": "pcm0", "cidrPool": pool,
			"peering": pgdoc.M{"enabled": true, "gateway": pgdoc.M{"address": "203.0.113.99", "port": 51820, "node": "pve1"}}}}})
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "fixture@pve!test", Secret: "fixture"}, "site", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	f.ps = ps
	ps.Peers = func(ctx context.Context, projectID string) ([]pve.PeerGrant, error) {
		rows, err := f.rows.Grants(ctx, "site", projectID)
		for i := range rows {
			rows[i].Zone = "pcm0"
		}
		return rows, err
	}
	if err := ps.ReconcileIsolation(ctx, "alpha", pool, nil, nil); err != nil {
		t.Fatal(err)
	}
	f.wire(f.projH)
	return f
}

func (f *peerAPI) wire(h *project.Handler) {
	h.SetSDNLock(lock.New(f.db))
	h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) { return f.ps, nil })
	h.SetPeerings(peering.NewRepo(f.db))
}

func (f *peerAPI) set(table, id string, fields pgdoc.M) {
	f.t.Helper()
	if ok, err := f.db.C(table).SetByID(f.t.Context(), id, fields, nil); err != nil || !ok {
		f.t.Fatalf("update %s/%s: %v", table, id, err)
	}
}

func (f *peerAPI) addSubnet(vnet string, base int) {
	bits := 26
	if base >= 192 {
		bits = 27
	}
	sub := fmt.Sprintf("192.0.2.%d/%d", base, bits)
	var ranges []string
	f.site.set(func() {
		f.site.subnets[vnet] = append(f.site.subnets[vnet], map[string]any{"subnet": "pcm0-" + sub, "cidr": sub, "gateway": fmt.Sprintf("192.0.2.%d", base+1)})
		for _, s := range f.site.subnets[vnet] {
			ranges = append(ranges, s["cidr"].(string))
		}
	})
	f.set("cloudResource", "net-"+vnet, pgdoc.M{"data.network.subnets": ranges})
}

func (f *peerAPI) call(rc *httpx.RequestContext, method, path, body string, status int) map[string]any {
	f.t.Helper()
	got, raw := f.doRC(rc, method, path, body)
	if got != status || strings.Contains(raw, "203.0.113.99") || strings.Contains(raw, "lastError") || strings.Contains(raw, "upstream detail") || strings.Contains(raw, "@") || strings.Contains(raw, "By\"") {
		f.t.Fatalf("%s %s: %d %s, want %d without private fields", method, path, got, raw, status)
	}
	var out struct{ Data map[string]any }
	if status != 204 && json.Unmarshal([]byte(raw), &out) != nil {
		f.t.Fatalf("bad envelope: %s", raw)
	}
	return out.Data
}

func browserPeer(sub string) *httpx.RequestContext {
	return &httpx.RequestContext{Sub: sub, Issuer: "customer"}
}

func (f *peerAPI) ask() string {
	f.t.Helper()
	return f.call(browserPeer("ann"), "POST", peerA, peerAsk, 202)["id"].(string)
}

func TestNetworkPeeringAPI(t *testing.T) {
	f := newPeerAPI(t)
	ann, bob := browserPeer("ann"), browserPeer("bob")
	id := f.ask()
	if v := f.call(ann, "POST", peerA, peerAsk, 200); v["id"] != id || v["direction"] != "outgoing" || len(v["peer"].(map[string]any)) != 2 {
		t.Fatal(v)
	}
	if v := f.call(browserPeer("both"), "POST", peerB, peerAskBack, 200); v["direction"] != "incoming" || v["status"] != "waiting" {
		t.Fatal(v)
	}
	for _, op := range []struct{ method, path string }{{"POST", "/accept"}, {"POST", "/reject"}, {"DELETE", ""}} {
		code, got := f.do("bob", op.method, peerC+"/"+id+op.path, peerConsent)
		_, missing := f.do("bob", op.method, peerC+"/unknown"+op.path, peerConsent)
		if code != 404 || got != missing {
			t.Fatalf("third project: %d %s vs %s", code, got, missing)
		}
		f.want("reader", op.method, peerB+"/"+id+op.path, peerConsent, 403)
	}
	f.want("reader", "POST", peerB, peerAskBack, 403)
	f.want("ann", "POST", peerA+"/"+id+"/accept", peerConsent, 404)
	f.want("ann", "POST", peerA+"/"+id+"/reject", "", 404)
	f.want("ann", "GET", peerB, "", 404)
	if items := f.call(bob, "GET", peerC, "", 200)["items"].([]any); len(items) != 0 {
		t.Fatal(items)
	}
	if items := f.call(bob, "GET", peerB+"?networkId=net-a", "", 200)["items"].([]any); len(items) != 0 {
		t.Fatal(items)
	}
	v := f.call(browserPeer("reader"), "GET", peerB+"?networkId=net-b", "", 200)["items"].([]any)[0].(map[string]any)
	peer := v["peer"].(map[string]any)
	if peer["organizationName"] != "First" || peer["projectName"] != "alpha project" || peer["name"] != "network a" || v["sameLocation"] != true || v["expiresAt"] == nil {
		t.Fatal(v)
	}
	f.call(bob, "POST", peerB+"/"+id+"/reject", "", 204)
	f.want("ann", "DELETE", peerA+"/"+id, "", 404)
	id = f.ask()
	v = f.call(bob, "POST", peerB+"/"+id+"/accept", peerConsent, 200)
	if v["status"] != "connected" || v["expiresAt"] != nil {
		t.Fatal(v)
	}
	f.want("bob", "POST", peerB+"/"+id+"/reject", "", 409)
	f.set("networkPeering", id, pgdoc.M{"lastError": "upstream detail", "problem": peering.Unconfirmed})
	v = f.call(ann, "GET", peerA, "", 200)["items"].([]any)[0].(map[string]any)
	if v["peer"].(map[string]any)["name"] != "network b" || v["status"] != "unconfirmed" {
		t.Fatal(v)
	}
	f.set("project", "alpha", pgdoc.M{"status": project.StatusDisabled})
	v = f.call(ann, "DELETE", peerA+"/"+id, "", 202)
	if v["status"] != "removing" {
		t.Fatal(v)
	}
	f.want("bob", "POST", peerB, peerAskBack, 409)
	f.set("externalService", "site", pgdoc.M{"config.network.peering.enabled": false})
	f.want("bob", "GET", peerB, "", 200)
	f.want("bob", "DELETE", peerB+"/"+id, "", 202)
	var events []audit.AuditEvent
	if err := f.db.C("auditEvent").Find(t.Context(), pgdoc.M{"resourceType": "NETWORK_PEERING"}, &events); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, ev := range events {
		if ev.OrganizationID != f.project(ev.ProjectID).OrganizationID || ev.Actor == nil || ev.ProjectID == "alpha" && ev.Actor.ID == "bob" || ev.ProjectID == "beta" && ev.Actor.ID == "ann" {
			t.Fatal(ev)
		}
		counts[ev.ProjectID+"/"+ev.Action]++
	}
	for _, p := range []string{"alpha", "beta"} {
		for _, op := range []string{"ACCEPT", "REJECT", "END"} {
			if counts[p+"/NETWORK_PEERING_"+op] == 0 {
				t.Fatal(counts)
			}
		}
	}
	if counts["alpha/NETWORK_PEERING_REQUEST"] != 2 || counts["beta/NETWORK_PEERING_REQUEST"] != 0 {
		t.Fatal(counts)
	}
}

func TestNetworkPeeringBlindRequest(t *testing.T) {
	f := newPeerAPI(t)
	ann := browserPeer("ann")
	f.set("externalService", "site", pgdoc.M{"config.network.peering.enabled": false})
	for _, op := range []struct{ method, path string }{{"GET", ""}, {"POST", ""}, {"POST", "/unknown/accept"}, {"POST", "/unknown/reject"}, {"DELETE", "/unknown"}} {
		f.want("ann", op.method, peerA+op.path, peerAsk, 404)
	}
	f.want("ann", "POST", peerA, `{}`, 404)
	f.set("externalService", "site", pgdoc.M{"config.network.peering.enabled": true})
	f.want("ann", "POST", peerA, strings.Replace(peerAsk, "net-a", "net-c", 1), 404)
	f.set("cloudResource", "net-c", pgdoc.M{"projectId": "alpha"})
	own := `{"networkId":"net-a","peerProjectId":"alpha","peerNetworkId":"net-c"}`
	if code, body := f.doRC(&httpx.RequestContext{Sub: "ann", PAT: true}, "POST", peerA, own); code != 409 || !strings.Contains(body, "Already connected") {
		t.Fatalf("same project at one location: %d %s", code, body)
	}
	for _, bad := range []string{"", "wrong.id", strings.Repeat("a", 65)} {
		f.want("ann", "POST", peerA, strings.Replace(peerAsk, "beta", bad, 1), 400)
	}
	var previous string
	for _, tc := range []struct{ project, owner, kind, site, status string }{
		{"missing", "beta", "NETWORK", "site", "ENABLED"}, {"beta", "gamma", "NETWORK", "site", "ENABLED"}, {"beta", "beta", "SERVER", "site", "ENABLED"},
		{"beta", "beta", "NETWORK", "off", "ENABLED"}, {"beta", "beta", "NETWORK", "site", "DISABLED"}, {"beta", "beta", "NETWORK", "site", "ENABLED"},
	} {
		f.set("project", "beta", pgdoc.M{"status": tc.status})
		f.set("cloudResource", "net-b", pgdoc.M{"projectId": tc.owner, "type": tc.kind, "serviceId": tc.site})
		v := f.call(ann, "POST", peerA, strings.Replace(peerAsk, "beta", tc.project, 1), 202)
		id := v["id"].(string)
		if tc.owner != "beta" || tc.kind != "NETWORK" {
			if items := f.call(browserPeer("bob"), "GET", peerB, "", 200)["items"].([]any); len(items) > 0 {
				t.Fatal(items)
			}
			f.want("bob", "POST", peerB+"/"+id+"/accept", peerConsent, 404)
		}
		if v["status"] != "waiting" || v["sameLocation"] != nil || v["peer"].(map[string]any)["projectId"] != tc.project || len(v["peer"].(map[string]any)) != 2 {
			t.Fatal(v)
		}
		for _, k := range []string{"id", "createdAt", "expiresAt"} {
			delete(v, k)
		}
		raw, _ := json.Marshal(v)
		got := strings.Replace(string(raw), tc.project, "beta", 1)
		if previous != "" && got != previous {
			t.Fatalf("different response: %s vs %s", got, previous)
		}
		previous = got
		f.call(ann, "DELETE", peerA+"/"+id, "", 204)
	}
}

func TestNetworkPeeringMisaddressedRequest(t *testing.T) {
	for _, tc := range []struct {
		sub, status string
		code        int
	}{{"bob", "waiting", 202}, {"both", "connected", 200}} {
		t.Run(tc.sub, func(t *testing.T) {
			f := newPeerAPI(t)
			ann, caller := browserPeer("ann"), browserPeer(tc.sub)
			old := f.call(ann, "POST", peerA, strings.Replace(peerAsk, "beta", "betta", 1), 202)
			if items := f.call(caller, "GET", peerB, "", 200)["items"].([]any); len(items) != 0 {
				t.Fatal(items)
			}
			v := f.call(caller, "POST", peerB, peerAskBack, tc.code)
			if v["id"] == old["id"] || v["direction"] != "outgoing" || v["status"] != tc.status {
				t.Fatal(v)
			}
			items := f.call(ann, "GET", peerA, "", 200)["items"].([]any)
			if len(items) != 1 || items[0].(map[string]any)["id"] != v["id"] {
				t.Fatal(items)
			}
		})
	}
}

func TestNetworkPeeringExistingPair(t *testing.T) {
	f := newPeerAPI(t)
	both := browserPeer("both")
	f.set("project", "beta", pgdoc.M{"status": project.StatusDisabled})
	f.call(both, "POST", peerA, peerAsk, 409)
	if items := f.call(both, "GET", peerA, "", 200)["items"].([]any); len(items) != 0 {
		t.Fatal("failed immediate acceptance left a request")
	}
	id := f.ask()
	if v := f.call(both, "POST", peerA, peerAsk, 200); v["id"] != id || v["status"] != "waiting" {
		t.Fatal(v)
	}
	f.addSubnet("a", 224)
	f.call(both, "POST", peerA, peerAsk, 409)
	if row, err := f.rows.Get(t.Context(), id); err != nil || row.State != peering.Pending || len(row.Requester.CIDRs) != 1 {
		t.Fatal("failed replacement lost the original consent", err)
	}
}

// holdNetworks stands for a long network change elsewhere, and reports every look at Proxmox.
func (f *peerAPI) holdNetworks() {
	f.t.Helper()
	_, release, ok, err := lock.New(f.db).HoldWork(f.t.Context(), project.SDNApplyLockName, project.SDNApplyMaxFor, 0)
	if err != nil || !ok {
		f.t.Fatal(ok, err)
	}
	f.t.Cleanup(release)
	f.projH.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) {
		f.t.Error("asked Proxmox")
		return f.ps, nil
	})
}

// A request that changes nothing takes no lock that other customers wait for, and asks Proxmox nothing.
func TestNetworkPeeringRepeatTakesNoLock(t *testing.T) {
	f := newPeerAPI(t)
	id := f.ask()
	f.holdNetworks()
	for _, tc := range []struct{ sub, path, body, direction string }{{"ann", peerA, peerAsk, "outgoing"}, {"both", peerA, peerAsk, "outgoing"}, {"bob", peerB, peerAskBack, "incoming"}} {
		if v := f.call(browserPeer(tc.sub), "POST", tc.path, tc.body, 200); v["id"] != id || v["status"] != "waiting" || v["direction"] != tc.direction {
			t.Fatal(tc, v)
		}
	}
	// A typed project that is wrong still learns nothing of the row.
	f.set("networkPeering", id, pgdoc.M{"requester.projectId": "gamma"})
	f.want("bob", "POST", peerB, peerAskBack, 200)
	f.want("ann", "POST", peerA, peerAsk, 404)
	f.set("networkPeering", id, pgdoc.M{"requester.projectId": "alpha", "state": peering.Active})
	f.call(browserPeer("ann"), "POST", peerA, peerAsk, 200)
	f.set("networkPeering", id, pgdoc.M{"state": peering.Removing})
	if code, body := f.do("ann", "POST", peerA, peerAsk); code != 409 || !strings.Contains(body, "still being closed") {
		t.Fatal(code, body)
	}
}

func TestNetworkPeeringConsent(t *testing.T) {
	f := newPeerAPI(t)
	id := f.ask()
	accept := func() string { return peerB + "/" + id + "/accept" }
	f.want("bob", "POST", accept(), `{"localNetworkId":"net-b","peerNetworkId":"net-a"}`, 400)
	for _, bad := range []string{"net-a", "net-b", "192.0.2.0/26", "192.0.2.64/26"} {
		f.want("bob", "POST", accept(), strings.Replace(peerConsent, bad, "changed", 1), 409)
	}
	for _, p := range []string{"beta", "alpha"} {
		f.set("project", p, pgdoc.M{"status": project.StatusDisabled})
		if code, body := f.do("bob", "POST", accept(), peerConsent); code != 409 || p == "alpha" && !strings.Contains(body, "The other project cannot be connected now") {
			t.Fatal(code, body)
		}
		f.set("project", p, pgdoc.M{"status": project.StatusEnabled})
	}
	f.set("networkPeering", id, pgdoc.M{"expiresAt": time.Now().Add(-time.Second)})
	f.want("bob", "POST", accept(), peerConsent, 409)
	old := id
	id = f.ask()
	if id == old {
		t.Fatal("expired request was not replaced")
	}
	f.addSubnet("b", 192)
	f.want("bob", "POST", accept(), peerConsent, 409)
	updated := strings.Replace(peerConsent, `"192.0.2.64/26"`, `"192.0.2.64/26","192.0.2.192/27"`, 1)
	f.addSubnet("a", 224)
	if code, body := f.do("bob", "POST", accept(), updated); code != 409 || !strings.Contains(body, "other side has to ask again") {
		t.Fatal(code, body)
	}
	v := f.call(browserPeer("bob"), "GET", peerB, "", 200)["items"].([]any)[0].(map[string]any)
	if v["status"] != "waiting" || len(v["local"].(map[string]any)["cidrs"].([]any)) != 2 || len(v["peer"].(map[string]any)["cidrs"].([]any)) != 1 {
		t.Fatal(v)
	}
	old, id = id, f.ask()
	if id == old {
		t.Fatal("changed request was not replaced")
	}
	updated = strings.Replace(updated, `"192.0.2.0/26"`, `"192.0.2.0/26","192.0.2.224/27"`, 1)
	f.want("bob", "POST", accept(), updated, 200)
}

func TestNetworkPeeringCredentials(t *testing.T) {
	for _, kind := range []string{"session", "personal", "project"} {
		t.Run(kind, func(t *testing.T) {
			f := newPeerAPI(t)
			pat := browserPeer("both")
			pat.PAT = true
			var id string
			switch kind {
			case "session":
				if v := f.call(browserPeer("both"), "POST", peerA, peerAsk, 200); v["status"] != "connected" {
					t.Fatal(v)
				}
				return
			case "personal":
				id = f.call(pat, "POST", peerA, peerAsk, 202)["id"].(string)
			case "project":
				a := auth.New(nil)
				a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
				f.projH.SetProjectTokens(f.db.C("access_tokens"), 30)
				a.SetProjectTokenLookup(f.projH.LookupProjectToken)
				mint := func(level string) string {
					code, body := f.do("both", "POST", "/project/alpha/access-tokens", `{"name":"peering","level":"`+level+`"}`)
					var result struct{ Data struct{ Token string } }
					if code != 200 || json.Unmarshal([]byte(body), &result) != nil || result.Data.Token == "" {
						t.Fatalf("issue %s token: %d", level, code)
					}
					return result.Data.Token
				}
				read, manage := mint("read"), mint("manage")
				r := chi.NewRouter()
				r.Use(a.Enforce)
				r.Mount("/api/v1", f.router)
				call := func(token, method string, status int) string {
					req := httptest.NewRequest(method, "/api/v1"+peerA, strings.NewReader(peerAsk))
					req.Header.Set("Authorization", "Bearer "+token)
					w := httptest.NewRecorder()
					r.ServeHTTP(w, req)
					if w.Code != status {
						t.Fatal(w.Code, w.Body)
					}
					return w.Body.String()
				}
				call(read, "GET", 200)
				call(read, "POST", 403)
				var out struct{ Data struct{ ID string } }
				if err := json.Unmarshal([]byte(call(manage, "POST", 202)), &out); err != nil {
					t.Fatal(err)
				}
				id = out.Data.ID
			}
			f.site.set(func() { f.site.noRules = true })
			v := f.call(pat, "POST", peerB+"/"+id+"/accept", peerConsent, 200)
			if v["status"] != "connecting" {
				t.Fatal(v)
			}
		})
	}
}

func TestNetworkPeeringLimits(t *testing.T) {
	f := newPeerAPI(t)
	ctx := t.Context()
	local := peering.Side{ProjectID: "alpha", NetworkID: "net-a", ServiceID: "site", VNet: "a", CIDRs: []string{"192.0.2.0/26"}}
	var first string
	for i := range 21 {
		remote := peering.Side{ProjectID: "gamma", NetworkID: fmt.Sprintf("sender-%d", i), ServiceID: "site", VNet: "c", CIDRs: []string{"192.0.2.128/26"}}
		row, _, err := f.rows.Request(ctx, peering.Peering{Requester: remote, Accepter: peering.Side{ProjectID: "beta", NetworkID: "net-b"}})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = row.ID
		}
		if i < 20 {
			if _, _, err := f.rows.Request(ctx, peering.Peering{Requester: local, Accepter: remote}); err != nil {
				t.Fatal(err)
			}
		}
	}
	items := f.call(browserPeer("bob"), "GET", peerB, "", 200)["items"].([]any)
	if len(items) != 20 || items[0].(map[string]any)["id"] != first || items[19].(map[string]any)["peer"].(map[string]any)["networkId"] != "sender-19" {
		t.Fatal("expected oldest 20 incoming requests")
	}
	f.holdNetworks()
	refused := func(why string) {
		t.Helper()
		if code, body := f.do("ann", "POST", peerA, peerAsk); code != 409 || !strings.Contains(body, why) {
			t.Fatal(code, body)
		}
	}
	refused("20 open requests")
	outgoing, err := f.rows.ForProject(ctx, "alpha")
	if err != nil || len(outgoing) != 20 {
		t.Fatal(len(outgoing), err)
	}
	for _, row := range outgoing[:10] {
		f.set("networkPeering", row.ID, pgdoc.M{"state": peering.Active})
	}
	refused("10 live connections")
}

// The limit of the receiving network counts before the lock too, but only for a caller who may accept there.
func TestNetworkPeeringLimitsOfReceiver(t *testing.T) {
	f := newPeerAPI(t)
	for i := range 10 {
		remote := peering.Side{ProjectID: "gamma", NetworkID: fmt.Sprintf("sender-%d", i), ServiceID: "site", VNet: "c", CIDRs: []string{"192.0.2.128/26"}}
		row, _, err := f.rows.Request(t.Context(), peering.Peering{Requester: remote, Accepter: peering.Side{ProjectID: "beta", NetworkID: "net-b"}})
		if err != nil {
			t.Fatal(err)
		}
		f.set("networkPeering", row.ID, pgdoc.M{"state": peering.Active})
	}
	refused := func(sub, path, body, why string) {
		t.Helper()
		if code, got := f.doRC(browserPeer(sub), "POST", path, body); code != 409 || !strings.Contains(got, why) {
			t.Fatal(code, got)
		}
	}
	refused("both", peerA, strings.Replace(peerAsk, "beta", "gamma", 1), "no longer available") // not gamma's network
	id := f.ask()                                                                               // a blind request does not tell
	f.holdNetworks()
	refused("bob", peerB+"/"+id+"/accept", peerConsent, "10 live connections")
	f.call(browserPeer("ann"), "DELETE", peerA+"/"+id, "", 204)
	refused("both", peerA, peerAsk, "10 live connections")
	if rows, err := f.rows.ForProject(t.Context(), "alpha"); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}

func TestNetworkPeeringRaces(t *testing.T) {
	for _, end := range []bool{false, true} {
		t.Run(fmt.Sprintf("end=%t", end), func(t *testing.T) {
			f := newPeerAPI(t)
			id := f.ask()
			other := project.NewHandler(f.projSvc, f.projPolicy, f.orgSvc, user.NewRepo(f.db), audit.NewService(audit.NewRepo(f.db), slog.Default()), f.billing, cloud.NewRepo(f.db), externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("test-key")), nil, nil, "r1")
			f.wire(other)
			second := *f.authzFixture
			second.router = chi.NewRouter()
			other.Routes(second.router)
			post := peerB + "/" + id + "/accept"
			result := make(chan int, 1)
			go func() { code, _ := second.do("bob", "POST", post, peerConsent); result <- code }()
			if !end {
				code, _ := f.do("bob", "POST", post, peerConsent)
				if otherCode := <-result; !(code == 200 && otherCode == 409 || code == 409 && otherCode == 200) {
					t.Fatal(code, otherCode)
				}
			} else {
				code, _ := f.do("ann", "DELETE", peerA+"/"+id, "")
				accepted := <-result
				row, err := f.rows.Get(t.Context(), id)
				if !(code == 204 && accepted == 404 && err == peering.ErrNotFound || code == 202 && accepted == 200 && row.State == peering.Removing) {
					t.Fatal(code, accepted, row.State, err)
				}
			}
		})
	}
}
