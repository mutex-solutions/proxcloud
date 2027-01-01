//go:build integration

package project

import (
	"context"
	"crypto/elliptic"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The whole tenant path of HTTP rules and cookies on a real database and a faked pair: who may save them, when the
// provider's offer is needed, which certificates they need, and that a refused save changes nothing.
func TestLBHTTPAdmissionPostgres(t *testing.T) {
	const sentinel = "private-input.example.org"
	ctx := t.Context()
	logs := lbLogs(t)
	x := newCertFixture(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := x.db.Pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	offer := func(id string, open bool) {
		t.Helper()
		exec(`UPDATE "externalService" SET doc = jsonb_set(doc, '{config,lbHttpRouting}', to_jsonb($2::boolean)) WHERE id = $1`, id, open)
	}
	// svc2 is another provider of the project, and p2 another tenant's project on svc.
	insert := func(table string, doc pgdoc.M) {
		t.Helper()
		if _, err := x.db.C(table).InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	insert("externalService", pgdoc.M{"_id": "svc2", "type": "CLOUD", "config": pgdoc.M{"provider": "proxmox", "lbHttpRouting": true}})
	insert("project", pgdoc.M{"_id": "p2", "name": "p2", "status": StatusEnabled, "organizationId": "org2",
		"services": []any{pgdoc.M{"serviceId": "svc"}}, "memberships": []any{pgdoc.M{"sub": "other", "role": RoleOwner}}})
	insert("organization_members", pgdoc.M{"organizationId": "org2", "sub": "other", "roles": []string{"MEMBER"}})
	exec(`UPDATE "project" SET doc = jsonb_set(doc, '{services}', '[{"serviceId":"svc"},{"serviceId":"svc2"}]') WHERE id = 'p1'`)

	// Server 101 is the project's, on the balancer's network, and 102 is p2's.
	for id, project := range map[string]string{"101": "p1", "102": "p2"} {
		if _, err := x.h.publicIPs.col.InsertOne(ctx, &PublicIP{ServiceID: "svc", NetworkID: "v1", ServerID: id, ProjectID: project, NIC: privateNIC, IP: "10.0.0." + id}); err != nil {
			t.Fatal(err)
		}
	}
	lists, onList := 0, func() {}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api2/json/cluster/resources" {
			x.f.ServeHTTP(w, r)
			return
		}
		lists++
		onList()
		rec := httptest.NewRecorder()
		x.f.ServeHTTP(rec, r)
		var reply struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Error(err)
		}
		reply.Data = append(reply.Data, map[string]any{"type": "qemu", "vmid": 101, "pool": "pc-p1", "status": "running"}, map[string]any{"type": "qemu", "vmid": 102, "pool": "pc-p2", "status": "running"})
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	x.h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
	x.h.billing = billing.NewRepo(x.db) // a detail shows its price
	row := x.balancer("abc", "203.0.113.10")

	config := func(listeners, pools string) map[string]any {
		t.Helper()
		var data map[string]any
		if err := json.Unmarshal([]byte(`{"listeners":[`+listeners+`],"pools":[`+pools+`]}`), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	http80 := func(rules ...string) string {
		return `{"port":80,"protocol":"http","pool":"web","rules":[` + strings.Join(rules, ",") + `]}`
	}
	https443 := func(certs string, rules ...string) string {
		return `{"port":443,"protocol":"https","pool":"web","certificates":[` + certs + `],"rules":[` + strings.Join(rules, ",") + `]}`
	}
	const (
		web    = `{"name":"web","protocol":"http"}`
		api    = `{"name":"api","protocol":"http","members":[{"serverId":"101","port":8080}]}`
		sticky = `{"name":"api","protocol":"http","members":[{"serverId":"101","port":8080}],"sessionPersistence":{"type":"cookie","timeout":1800}}`
		ruleA  = `{"host":"` + sentinel + `","pathPrefix":"/api","action":"forward","pool":"api"}`
		ruleB  = `{"path":"/off","action":"fixed","status":503}`
		ruleC  = `{"path":"/gone","action":"fixed","status":404}`
	)
	stored := func() map[string]any {
		t.Helper()
		cr, err := x.h.cloud.FindByID(ctx, row.ID)
		if err != nil || cr == nil {
			t.Fatalf("read balancer: %v", err)
		}
		lb, _ := cr.Data[lbDataKey].(map[string]any)
		return lb
	}
	// guarded adds the lists as read, as a client does before every save.
	guarded := func(data map[string]any) map[string]any {
		t.Helper()
		lb := stored()
		out := maps.Clone(data)
		out["expected"] = map[string]any{"listeners": lb["listeners"], "pools": lb["pools"]}
		return out
	}
	save := func(data map[string]any) error { return x.h.pveLBUpdateConfig(ctx, x.es, x.proj, row, data) }
	accept := func(t *testing.T, data map[string]any) {
		t.Helper()
		if err := save(guarded(data)); err != nil {
			t.Fatal(err)
		}
		if stored()["converged"] != false {
			t.Fatal("a saved change reads as applied")
		}
	}
	refuse := func(t *testing.T, name string, code int, say string, data map[string]any) {
		t.Helper()
		before := stored()
		err := save(data)
		if statusOf(err) != code || !strings.Contains(err.Error(), say) || strings.Contains(err.Error(), sentinel) {
			t.Errorf("%s: %v, want %d with %q and no input", name, err, code, say)
		}
		if !reflect.DeepEqual(stored(), before) {
			t.Errorf("%s: a refused save changed the row", name)
		}
	}
	router := chi.NewRouter()
	x.h.Routes(router)
	call := func(rc httpx.RequestContext, method, path string, body any, header ...string) (int, string) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		if len(header) == 2 {
			r.Header.Set(header[0], header[1])
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), &rc)))
		if w.Code >= 400 && strings.Contains(w.Body.String(), sentinel) {
			t.Errorf("%s %s: the refusal repeats the input", method, path)
		}
		return w.Code, w.Body.String()
	}
	owner := httpx.RequestContext{Sub: "owner"}
	action := func(verb string, data any) map[string]any { return map[string]any{"action": verb, "data": data} }
	path := "/project/p1/cloud/" + row.ID

	t.Run("closed offer", func(t *testing.T) {
		next := config(http80(ruleB), web)
		refuse(t, "no key", http.StatusConflict, "does not offer", guarded(next))
		offer("svc", false)
		refuse(t, "closed", http.StatusConflict, "does not offer", guarded(next))
		refuse(t, "cookie", http.StatusConflict, "does not offer", guarded(config(`{"port":80,"protocol":"http","pool":"api"}`, sticky)))
		refuse(t, "no baseline", http.StatusConflict, "as expected", next)
		// The header names a provider that offers it. The row's own provider decides.
		if code, body := call(owner, http.MethodPost, path+"/action", action("UPDATE_CONFIG", guarded(next)), "x-service-id", "svc2"); code != http.StatusConflict || !strings.Contains(body, "does not offer") {
			t.Errorf("another provider's offer: %d %s", code, body)
		}
		offer("svc", true)
		exec(`UPDATE "externalService" SET doc = jsonb_set(doc, '{status}', '"DISABLED"') WHERE id = 'svc'`)
		refuse(t, "provider off", http.StatusConflict, "does not offer", guarded(next))
		exec(`UPDATE "externalService" SET doc = doc - 'status' WHERE id = 'svc'`)
		if lists != 0 {
			t.Errorf("refusals made %d reads of Proxmox", lists)
		}
	})

	t.Run("saved and served", func(t *testing.T) {
		code, body := call(owner, http.MethodPost, path+"/action", action("UPDATE_CONFIG", guarded(config(http80(ruleA, ruleB, ruleC), web+","+sticky))))
		if code != http.StatusOK || !strings.Contains(body, `"converged":true`) {
			t.Fatalf("UPDATE_CONFIG: %d %s", code, body)
		}
		for _, vm := range []string{"301", "302"} {
			x.f.set(vm, func(g *lbGuest) {
				if !strings.Contains(g.loaded, "use_backend") || !strings.Contains(g.loaded, "cookie PCLB_api insert") || !strings.Contains(g.loaded, "10.0.0.101:8080") {
					t.Errorf("appliance %s does not serve the policy", vm)
				}
			})
		}
		if code, body := call(owner, http.MethodPost, path+"/action", action("GET_HEALTH", nil)); code != http.StatusOK || !strings.Contains(body, `"pool":"api"`) {
			t.Errorf("health of a pool only a rule names: %d %s", code, body)
		}
	})

	t.Run("who may", func(t *testing.T) {
		var membership string
		if err := x.db.Pool.QueryRow(ctx, `SELECT id FROM "organization_members" WHERE doc->>'sub' = 'owner'`).Scan(&membership); err != nil {
			t.Fatal(err)
		}
		other := httpx.RequestContext{Sub: "other"}
		reader := httpx.RequestContext{Sub: "owner", ProjectToken: &httpx.ProjectToken{ProjectID: "p1", Level: "read", MembershipID: membership, ReadRequest: true}}
		before := stored()
		update := action("UPDATE_CONFIG", guarded(config(http80(ruleB), web+","+sticky)))
		create := map[string]any{"type": "LOAD_BALANCER", "data": map[string]any{"name": "x"}}
		for _, c := range []struct {
			name, method, path string
			rc                 httpx.RequestContext
			body               any
			ok                 bool
		}{
			{"stranger's list", http.MethodPost, "/project/p1/resource?type=LOAD_BALANCER", other, nil, false},
			{"stranger's detail", http.MethodGet, path, other, nil, false},
			{"stranger's create", http.MethodPost, "/project/p1/cloud", other, create, false},
			{"stranger's update", http.MethodPost, path + "/action", other, update, false},
			{"stranger's health", http.MethodPost, path + "/action", other, action("GET_HEALTH", nil), false},
			{"stranger's delete", http.MethodDelete, path, other, nil, false},
			{"detail through p2", http.MethodGet, "/project/p2/cloud/" + row.ID, other, nil, false},
			{"update through p2", http.MethodPost, "/project/p2/cloud/" + row.ID + "/action", other, update, false},
			{"health through p2", http.MethodPost, "/project/p2/cloud/" + row.ID + "/action", other, action("GET_HEALTH", nil), false},
			{"delete through p2", http.MethodDelete, "/project/p2/cloud/" + row.ID, other, nil, false},
			{"reader's list", http.MethodPost, "/project/p1/resource?type=LOAD_BALANCER", reader, nil, true},
			{"reader's detail", http.MethodGet, path, reader, nil, true},
			{"reader's create", http.MethodPost, "/project/p1/cloud", reader, create, false},
			{"reader's update", http.MethodPost, path + "/action", reader, update, false},
			{"reader's health", http.MethodPost, path + "/action", reader, action("GET_HEALTH", nil), false},
			{"reader's delete", http.MethodDelete, path, reader, nil, false},
		} {
			code, body := call(c.rc, c.method, c.path, c.body)
			if c.ok != (code == http.StatusOK) || !c.ok && code != http.StatusForbidden && code != http.StatusNotFound || c.ok != strings.Contains(body, sentinel) {
				t.Errorf("%s: %d", c.name, code)
			}
		}
		if code, body := call(other, http.MethodPost, "/project/p2/resource?type=LOAD_BALANCER", nil); code != http.StatusOK || strings.Contains(body, row.ID) {
			t.Errorf("p2's list: %d %s", code, body)
		}
		// Under the lock too, when the row went to another project since the route read it.
		if err := x.h.pveLBUpdateConfig(ctx, x.es, &Project{ID: "p2"}, row, guarded(config(http80(ruleB), web))); statusOf(err) != http.StatusNotFound {
			t.Errorf("the lock holder took another project's row: %v", err)
		}
		if !reflect.DeepEqual(stored(), before) {
			t.Error("a refused request changed the row")
		}
	})

	t.Run("reduced on a closed offer", func(t *testing.T) {
		pools := web + "," + sticky
		offer("svc", false)
		for name, next := range map[string]map[string]any{
			"reordered": config(http80(ruleC, ruleA), pools),
			"edited":    config(http80(ruleA, strings.Replace(ruleB, "503", "403", 1)), pools),
			"added":     config(http80(ruleA, ruleB, ruleC, `{"path":"/new","action":"fixed","status":404}`), pools),
			"moved":     config(strings.Replace(http80(ruleA), "80", "81", 1), pools),
			"retimed":   config(http80(ruleA), web+","+strings.Replace(sticky, "1800", "3600", 1)),
		} {
			refuse(t, name, http.StatusConflict, "does not offer", guarded(next))
		}
		refuse(t, "removal without the baseline", http.StatusConflict, "as expected", config(http80(), web))
		refuse(t, "cookie without its last reference", http.StatusBadRequest, "cookies need", guarded(config(http80(ruleB), pools)))
		accept(t, config(http80(ruleA, ruleB, ruleC), web+","+strings.Replace(sticky, "8080", "8081", 1)))
		accept(t, config(http80(ruleA, ruleC), pools))
		if rules := x.row("abc").Listeners[0].Rules; len(rules) != 2 || rules[0].Host != sentinel || rules[1].Path != "/gone" {
			t.Fatalf("the rules beside the removed one changed: %d left", len(rules))
		}
		accept(t, config(http80(), web)) // the last rules and the cookie together
		if x.row("abc").HasHTTPPolicy() {
			t.Fatal("a policy is left")
		}
		refuse(t, "a removed rule again", http.StatusConflict, "does not offer", guarded(config(http80(ruleC), web)))
		if err := save(config(http80(), web)); err != nil {
			t.Fatalf("a change without any policy needs a baseline: %v", err)
		}
		offer("svc", true)
	})

	t.Run("members", func(t *testing.T) {
		for _, id := range []string{"102", "999"} { // p2's, and none: the same answer
			refuse(t, "server "+id, http.StatusBadRequest, "Server "+id+" is not a server on this load balancer's network",
				guarded(config(http80(ruleA), web+","+strings.Replace(api, "101", id, 1))))
		}
		forged := config(http80(ruleA), web+`,{"name":"api","protocol":"http","members":[{"serverId":"101","port":8080,"address":"10.0.0.102","stamp":"7","node":true}]}`)
		accept(t, forged)
		if m := x.row("abc").Pools[1].Members[0]; m.Address != "10.0.0.101" || m.Stamp != "" || m.Node {
			t.Fatalf("a member took what the request said: %+v", m)
		}
		accept(t, config(http80(), web))
	})

	t.Run("certificates", func(t *testing.T) {
		key := lbcerttest.EC(t, elliptic.P256())
		issue := func(name string, end time.Duration, host string) string {
			return `"` + x.upload(name, lbcerttest.New(t, key, time.Now().Add(end), host)).ID + `"`
		}
		shop, wild, old := issue("shop", time.Hour, "shop.example.org"), issue("wild", time.Hour, "*.example.net"), issue("old", -time.Hour, "old.example.org")
		waiting := `"` + x.pending("waiting", lbCertIssuing) + `"`
		foreign, _, err := x.h.lbCertStore(ctx, "p2", "other", "shop", lbcerttest.New(t, key, time.Now().Add(time.Hour), "shop.example.org").Chain, lbcerttest.New(t, key, time.Now().Add(time.Hour), "shop.example.org").Key)
		if err != nil {
			t.Fatal(err)
		}
		on := func(host string) string { return `{"host":"` + host + `","action":"fixed","status":404}` }
		to := func(host string) string { return `{"host":"` + host + `","action":"redirect_https"}` }
		const uncovered = "no certificate of its HTTPS listener"
		for name, c := range map[string]struct{ listeners, say string }{
			"another name":              {https443(shop, on(sentinel)), uncovered},
			"expired":                   {https443(old, on("old.example.org")), uncovered},
			"being issued":              {https443(waiting, on("shop.example.org")), uncovered},
			"two labels under wildcard": {https443(wild, on("a.b.example.net")), uncovered},
			"redirect":                  {http80(to(sentinel)) + "," + https443(shop), uncovered},
			"redirect to expired":       {http80(to("old.example.org")) + "," + https443(old), uncovered},
			"another project's":         {https443(`"`+foreign.ID+`"`, on("shop.example.org")), "not a certificate of this project"},
			"none by that id":           {https443(`"nope"`, on("shop.example.org")), "not a certificate of this project"},
		} {
			refuse(t, name, http.StatusBadRequest, c.say, guarded(config(c.listeners, web)))
		}
		redirect := http80(to("www.example.net"))
		accept(t, config(redirect+","+https443(shop+","+wild, on("shop.example.org"), on("a.example.net"), ruleC), web))
		// The list of certificates of an unchanged rule and of an unchanged redirect counts.
		refuse(t, "the rule's certificate taken off", http.StatusBadRequest, uncovered, guarded(config(redirect+","+https443(wild, on("shop.example.org")), web)))
		refuse(t, "the redirect's certificate taken off", http.StatusBadRequest, uncovered, guarded(config(redirect+","+https443(shop, on("shop.example.org")), web)))
		// An expired certificate does not hold up a removal above the rule, and no new rule goes on it.
		exec(`UPDATE "lb_certificates" SET doc = jsonb_set(doc, '{notAfter}', '"2020-01-01T00:00:00Z"') WHERE id = $1`, strings.Trim(wild, `"`))
		refuse(t, "a new rule on it", http.StatusBadRequest, uncovered, guarded(config(redirect+","+https443(shop+","+wild, on("b.example.net")), web)))
		accept(t, config(redirect+","+https443(shop+","+wild, on("a.example.net"), ruleC), web))
		// What is served is not replaced by a certificate that is still being issued.
		refuse(t, "a waiting one first", http.StatusConflict, "still being issued", guarded(config(https443(waiting+","+shop, on("shop.example.org")), web)))
		accept(t, config(http80(), web))
	})

	t.Run("too large", func(t *testing.T) {
		// Slashes grow in the encoded request: the file itself is still within its limit here.
		var listeners []string
		for n := 0; ; n++ {
			if n%16 == 0 {
				listeners = append(listeners, fmt.Sprintf(`{"port":%d,"protocol":"http","pool":"web","rules":[`, 1000+n))
			} else {
				listeners[len(listeners)-1] += ","
			}
			listeners[len(listeners)-1] += fmt.Sprintf(`{"path":"/%d%s","action":"fixed","status":404}`, n, strings.Repeat("/a", 95))
			next := config(strings.Join(listeners, "]},")+"]}", web)
			spec, err := lbSpecOfRequest(next)
			if err != nil {
				t.Fatal(err)
			}
			rendered := pve.RenderHAProxyOn(spec, []string{"203.0.113.10"})
			if pve.LBHTTPFits(rendered) {
				continue
			}
			if len(rendered) > pve.LBMaxConfig {
				t.Fatal("the file limit came before the encoded one")
			}
			refuse(t, "encoded request", http.StatusBadRequest, "too large", guarded(next))
			return
		}
	})

	t.Run("changed while it is checked", func(t *testing.T) {
		defer func() { onList = func() {} }()
		next := config(http80(ruleB), web)
		x.status(StatusDisabled)
		refuse(t, "suspended", http.StatusConflict, "suspended", guarded(next))
		x.status(StatusDeleteInProgress)
		refuse(t, "deleting", http.StatusConflict, "being deleted", guarded(config(http80(), web)))
		x.status(StatusEnabled)
		onList = func() { x.status(StatusDisabled) }
		refuse(t, "suspended meanwhile", http.StatusConflict, "suspended", guarded(next))
		x.status(StatusEnabled)
		onList = func() { x.status(StatusScheduledForDeletion) }
		refuse(t, "deleted meanwhile", http.StatusConflict, "being deleted", guarded(next))
		x.status(StatusEnabled)
		onList = func() { offer("svc", false) }
		refuse(t, "closed meanwhile", http.StatusConflict, "does not offer", guarded(next))
		offer("svc", true)

		// Another process has the lock since: what was read before is not written over its work.
		defer func(d time.Duration) { lbLease = d }(lbLease)
		lbLease = 2 * time.Second
		onList = func() {
			exec(`UPDATE "shedLock" SET doc = jsonb_set(doc, '{lockedBy}', '"another"') WHERE id = 'lb-lb-abc'`)
			time.Sleep(lbLease / 2) // the holder asks every quarter
		}
		before := stored()
		if err := save(guarded(next)); err == nil || !reflect.DeepEqual(stored(), before) {
			t.Fatalf("saved without the lock: %v", err)
		}
		if tag, err := x.db.Pool.Exec(ctx, `DELETE FROM "shedLock" WHERE id = 'lb-lb-abc' AND doc->>'lockedBy' = 'another'`); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("the save did not meet the loss of its lock: %v", err)
		}
	})

	t.Run("cluster's balancer", func(t *testing.T) {
		if _, err := x.h.lbEdit(ctx, x.es, row.ExternalID, func(lb *loadBalancer) { lb.Cluster = &lbCluster{ID: "k1"} }); err != nil {
			t.Fatal(err)
		}
		next := guarded(config(http80(ruleB), web))
		refuse(t, "under the lock", http.StatusConflict, "managed by Kubernetes cluster", next) // row was read before the cluster had it
		if code, _ := call(owner, http.MethodPost, path+"/action", action("UPDATE_CONFIG", next)); code != http.StatusConflict {
			t.Errorf("through the route: %d", code)
		}
	})

	// One event for the one save through the route, with the verb and without the policy. It is written in the background.
	var events []json.RawMessage
	for end := time.Now().Add(10 * time.Second); len(events) == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if err := x.db.C("auditEvent").Find(context.Background(), pgdoc.M{"action": "CLOUD_RESOURCE_ACTION"}, &events); err != nil {
			t.Fatal(err)
		}
	}
	saves := 0
	for _, ev := range events {
		if strings.Contains(string(ev), "UPDATE_CONFIG") {
			saves++
		}
		if strings.Contains(string(ev), sentinel) {
			t.Error("the audit trail holds a rule")
		}
	}
	if saves != 1 {
		t.Errorf("%d audit events of a saved configuration, want 1", saves)
	}
	if strings.Contains(logs(), sentinel) {
		t.Error("the log holds a rule")
	}
}
