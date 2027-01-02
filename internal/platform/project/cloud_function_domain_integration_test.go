//go:build integration

package project

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const addDomain = `{"hostname":"api.example.org"}`

// domainAPI is a location with its public edge, a public function of p and two members of p without all rights:
// "viewer" reads, "manager" also manages, and neither has api_access.
func domainAPI(t *testing.T) (e *fnEnv, id, path string) {
	t.Helper()
	e = newFnEnv(t)
	if err := e.db.C("roleDefinition").Ensure(e.ctx); err != nil {
		t.Fatal(err)
	}
	members := []any{map[string]any{"sub": "owner-p", "role": RoleOwner}}
	for sub, perms := range map[string][]string{
		"viewer": {"project:cloud_resource:read"}, "manager": {"project:cloud_resource:read", "project:cloud_resource:manage"},
	} {
		if _, err := e.db.C("roleDefinition").InsertOne(e.ctx, pgdoc.M{"_id": "r-" + sub, "organizationId": "org", "name": strings.ToUpper(sub), "permissions": perms}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.C("organization_members").InsertOne(e.ctx, pgdoc.M{"_id": "m-" + sub, "organizationId": "org", "sub": sub, "roles": []string{strings.ToUpper(sub)}}); err != nil {
			t.Fatal(err)
		}
		members = append(members, map[string]any{"sub": sub, "role": RoleMember})
	}
	// "outsider" belongs to another organization: a membership of p that was left behind gives nothing.
	if _, err := e.db.C("organization_members").InsertOne(e.ctx, pgdoc.M{"_id": "m-outsider", "organizationId": "org2", "sub": "outsider", "roles": []string{"OWNER"}}); err != nil {
		t.Fatal(err)
	}
	members = append(members, map[string]any{"sub": "outsider", "role": RoleOwner})
	e.project(pgdoc.M{"memberships": members})
	e.publicOn("p")
	id = e.ready(`{"name":"api","image":"nginx:1","exposure":"public"}`) // first: the fake cluster takes no RoleBinding of shared placement
	e.domainSite()
	return e, id, "/project/p/functions/" + id + "/domain"
}

func (e *fnEnv) bindings() int64 {
	e.t.Helper()
	n, err := e.h.functionDomains().Count(e.ctx, pgdoc.M{})
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

// domainIs reads the domain as the viewer does and compares its state.
func (e *fnEnv) domainIs(why, path, status, reason string) map[string]any {
	e.t.Helper()
	code, v := e.call("viewer", "GET", path, "")
	if got, _ := v["reasonCode"].(string); code != 200 || v["status"] != status || got != reason {
		e.t.Fatalf("%s: %d %v, want %s %q", why, code, v, status, reason)
	}
	return v
}

// Every verb asks for its permission on the project in the path and for a function of that project.
func TestFunctionDomainAccess(t *testing.T) {
	e, id, path := domainAPI(t)
	foreign := "/project/foreign/functions/" + id + "/domain"
	member, err := org.NewRepo(e.db).FindMember(e.ctx, "org", "owner-p")
	if err != nil || member == nil {
		t.Fatalf("the owner's membership: %v", err)
	}
	token := func(project, level, method string) int {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(addDomain))
		rc := &httpx.RequestContext{Sub: "owner-p", ProjectToken: &httpx.ProjectToken{ProjectID: project, Level: level, MembershipID: member.ID, ReadRequest: method == "GET"}}
		w := httptest.NewRecorder()
		e.router.ServeHTTP(w, r.WithContext(httpx.WithRC(e.ctx, rc)))
		return w.Code
	}
	// First without a domain, then with one: neither may be told apart by who may not read it.
	for _, there := range []bool{false, true} {
		read, before := 404, e.bindings()
		if there {
			read = 200
		}
		for _, c := range []struct {
			sub, method, path string
			want              int
		}{
			{"owner-foreign", "GET", path, 404}, {"owner-foreign", "POST", path, 404}, {"owner-foreign", "DELETE", path, 404},
			{"owner-foreign", "GET", foreign, 404}, {"owner-foreign", "POST", foreign, 404}, {"owner-foreign", "DELETE", foreign, 404},
			{"outsider", "GET", path, 404}, {"outsider", "POST", path, 404}, {"outsider", "DELETE", path, 404},
			{"owner-p", "GET", "/project/p/functions/not-an-id/domain", 404}, {"owner-p", "POST", "/project/p/functions/fn-0000000000000000/domain", 404},
			{"viewer", "GET", path, read}, {"viewer", "POST", path, 403}, {"viewer", "DELETE", path, 403},
			{"manager", "GET", path, read}, {"manager", "POST", path, 403}, // no api_access
		} {
			code, body := e.raw(c.sub, c.method, c.path, addDomain)
			if code != c.want {
				t.Errorf("domain %t: %q %s %s: %d %s, want %d", there, c.sub, c.method, c.path, code, body, c.want)
			}
			if c.want != 200 && strings.Contains(body, "xfd-") {
				t.Errorf("domain %t: %q %s %s shows the binding: %s", there, c.sub, c.method, c.path, body)
			}
		}
		for _, c := range []struct {
			project, level, method string
			want                   int
		}{
			{"p", "read", "GET", read}, {"p", "read", "POST", 403}, {"p", "read", "DELETE", 403}, {"p", "manage", "POST", 403},
			{"foreign", "full", "GET", 404}, {"foreign", "full", "POST", 404}, {"foreign", "full", "DELETE", 404},
		} {
			if code := token(c.project, c.level, c.method); code != c.want {
				t.Errorf("domain %t: token %s/%s %s: %d, want %d", there, c.project, c.level, c.method, code, c.want)
			}
		}
		if n := e.bindings(); n != before {
			t.Fatalf("a refused request changed the bindings: %d, want %d", n, before)
		}
		if !there {
			if code := token("p", "full", "POST"); code != 202 {
				t.Fatalf("a full token adds a domain: %d", code)
			}
		}
	}
	e.domainIs("after the refusals", path, "PENDING_DNS", "")
	if code := token("p", "manage", "DELETE"); code != 202 {
		t.Fatalf("a manage token removes the domain: %d", code)
	}
}

// Add, add again, remove, remove again: what each answers and records.
func TestFunctionDomainLifecycle(t *testing.T) {
	e, id, path := domainAPI(t)
	for _, body := range []string{``, `null`, `{}`, `[]`, `{"hostname":7}`, `{"hostname":"api.example.org","projectId":"foreign"}`, addDomain + addDomain,
		`{"hostname":"api.example.org","hostname":"other.example.org"}`, `{"Hostname":"api.example.org"}`, `{"hostname":"api.example.org","HOSTNAME":"other.example.org"}`,
		`{"hostname":"api.example.org","domains":null}`,
		`{"hostname":"example.org"}`, `{"hostname":"*.example.org"}`, `{"hostname":"https://api.example.org"}`, `{"hostname":"api.example.org:443"}`,
		`{"hostname":"192.0.2.7"}`, `{"hostname":"xn--bcher-kva.example.org"}`, `{"hostname":"x.edge.example.net"}`, `{"hostname":"x.fn.example"}`,
		`{"hostname":"` + strings.Repeat("a", 5000) + `.example.org"}`} {
		if code, out := e.raw("owner-p", "POST", path, body); code != 400 {
			t.Errorf("body %.60s: %d %s, want 400", body, code, out)
		}
	}
	if n := e.bindings(); n != 0 {
		t.Fatalf("refused bodies made %d bindings", n)
	}
	code, first := e.call("owner-p", "POST", path, addDomain)
	record, _ := first["trafficRecord"].(map[string]any)
	d, found, err := e.h.functionDomainOf(e.ctx, "p", id)
	if code != 202 || err != nil || !found || first["url"] != "https://api.example.org" || first["status"] != "PENDING_DNS" ||
		record["type"] != "CNAME" || record["name"] != "api.example.org" || record["target"] != "xfd-"+d.ID+".edge.example.net" {
		t.Fatalf("add: %d %v %v", code, first, err)
	}
	if end, err := time.Parse(time.RFC3339, strFrom(first["removalAt"])); err != nil || !end.Equal(d.CreatedAt.Add(functionDomainMaxAge)) {
		t.Errorf("a new domain ends at %v, want seven days after %s", first["removalAt"], d.CreatedAt)
	}
	if code, again := e.call("owner-p", "POST", path, `{"hostname":"API.example.org."}`); code != 202 || again["trafficRecord"].(map[string]any)["target"] != record["target"] {
		t.Errorf("the same name again: %d %v", code, again)
	}
	if code, out := e.raw("owner-p", "POST", path, `{"hostname":"other.example.org"}`); code != 409 || strings.Contains(out, "xfd-") {
		t.Errorf("a second name: %d %s", code, out)
	}

	// What the pass records is answered as a status, and nothing else of the record is.
	now := e.domainNow()
	set := func(kv pgdoc.M) {
		t.Helper()
		if _, err := e.h.functionDomains().SetByID(e.ctx, d.ID, kv, nil); err != nil {
			t.Fatal(err)
		}
	}
	set(pgdoc.M{"claim": d.Hostname, "checkedAt": now, "lastGoodAt": now, "wrongSince": now, "publishedUntil": now.Add(10 * time.Minute), "certificateNotAfter": now.Add(time.Hour)})
	v := e.domainIs("published", path, "ACTIVE", "")
	if keys := slices.Sorted(maps.Keys(v)); !slices.Equal(keys, []string{"certificateNotAfter", "checkedAt", "hostname", "status", "trafficRecord", "url"}) {
		t.Errorf("the answer has the keys %v", keys)
	}

	// Another replica archives the function's row first: the event of the removal tells as much as that of the add.
	if n, err := e.db.C("cloudResource").DeleteMany(e.ctx, pgdoc.M{"externalId": id}); err != nil || n != 1 {
		t.Fatalf("%d rows of the function: %v", n, err)
	}
	if code, out := e.raw("manager", "DELETE", path, ""); code != 202 || out != "" {
		t.Fatalf("remove: %d %q", code, out)
	}
	marked, _, _ := e.h.functionDomainOf(e.ctx, "p", id)
	e.domainIs("removed", path, "REMOVING", "")
	if code, _ := e.raw("manager", "DELETE", path, ""); code != 202 {
		t.Errorf("remove again: %d", code)
	}
	if again, _, _ := e.h.functionDomainOf(e.ctx, "p", id); marked.DeletingAt == nil || again.DeletingAt == nil || !again.DeletingAt.Equal(*marked.DeletingAt) {
		t.Error("a second removal moved the end of the first")
	}
	if code, _ := e.raw("owner-p", "POST", path, addDomain); code != 409 {
		t.Errorf("add while removing: %d", code)
	}
	if _, err := e.h.functionDomains().DeleteByID(e.ctx, d.ID); err != nil { // the pass has finished it
		t.Fatal(err)
	}
	if code, out := e.raw("owner-p", "DELETE", path, ""); code != 204 || out != "" {
		t.Errorf("remove what is not there: %d %q", code, out)
	}
	if code, _ := e.raw("owner-p", "GET", path, ""); code != 404 {
		t.Errorf("read what is not there: %d", code)
	}

	// One event for the add and one for the removal, whatever was refused or repeated, and nothing else of the function.
	verbs := map[string]int{}
	for range 50 {
		var events []map[string]any
		if err := e.db.C("auditEvent").Find(e.ctx, pgdoc.M{}, &events); err != nil {
			t.Fatal(err)
		}
		clear(verbs)
		for _, ev := range events {
			meta, _ := ev["resourceMetadata"].(map[string]any)
			if verb := strFrom(meta["verb"]); strings.HasSuffix(verb, "_DOMAIN") {
				verbs[verb]++
				if !maps.Equal(meta, map[string]any{"verb": verb, "functionId": id, "bindingId": d.ID, "hostname": d.Hostname}) ||
					ev["resourceType"] != cloud.TypeFunction || ev["resourceId"] != id || ev["resourceDisplayName"] != "api" || ev["projectId"] != "p" {
					t.Fatalf("event %s: %v", verb, ev)
				}
			}
		}
		if verbs["REMOVE_DOMAIN"] > 0 && verbs["ADD_DOMAIN"] > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if verbs["ADD_DOMAIN"] != 1 || verbs["REMOVE_DOMAIN"] != 1 {
		t.Errorf("events %v, want one of each", verbs)
	}
}

// Whatever takes the offer away refuses an add, and leaves the domain readable and removable. Neither of these two
// builds a cluster client, and why one cannot be built is not told to the caller or the log.
func TestFunctionDomainWithoutOffer(t *testing.T) {
	e, id, path := domainAPI(t)
	edge := e.block["publicEdge"]
	fn := func(kv pgdoc.M) {
		t.Helper()
		if _, err := e.h.fns.SetByID(e.ctx, id, kv, nil); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "kubeconfig-secret-words"
	logs, before := &lockedBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	var built atomic.Int32
	build := e.h.functionFor
	e.h.functionFor = func(es *externalservice.ExternalService) (*function.Service, error) {
		built.Add(1)
		return build(es)
	}
	for _, c := range []struct {
		why       string
		off, back func()
		add       int
	}{
		{"function suspended", func() { fn(pgdoc.M{"suspended": true}) }, func() { fn(pgdoc.M{"suspended": false}) }, 403},
		{"function private", func() { fn(pgdoc.M{"exposure": "private"}) }, func() { fn(pgdoc.M{"exposure": "public"}) }, 403},
		{"project off the list", func() { e.publicOn("foreign") }, func() { e.publicOn("p") }, 403},
		{"no public edge", func() { e.set(pgdoc.M{"publicEdge": nil}) }, func() { e.set(pgdoc.M{"publicEdge": edge}) }, 403},
		{"functions off", func() { e.set(pgdoc.M{"enabled": false}) }, func() { e.set(pgdoc.M{"enabled": true}) }, 403},
		{"provider disabled", func() { e.provider(externalservice.StatusDisabled, e.block) }, func() { e.set(nil) }, 403},
		{"project suspended", func() { e.project(pgdoc.M{"status": StatusDisabled}) }, func() { e.project(pgdoc.M{"status": StatusEnabled}) }, 409},
		{"provider cannot be opened", func() { e.svcErr = errors.New(secret) }, func() { e.svcErr = nil }, 503},
	} {
		if code, out := e.raw("owner-p", "POST", path, addDomain); code != 202 {
			t.Fatalf("add before %s: %d %s", c.why, code, out)
		}
		c.off()
		if code, out := e.raw("owner-p", "POST", path, addDomain); code != c.add || strings.Contains(out, secret) {
			t.Errorf("%s: add %d %s, want %d", c.why, code, out, c.add)
		}
		clients := built.Load()
		if c.add == 503 { // the offer stands, and the read does not try the cluster
			e.domainIs(c.why, path, "PENDING_DNS", "")
		} else {
			e.domainIs(c.why, path, "BLOCKED", "NOT_ELIGIBLE")
		}
		if code, out := e.raw("owner-p", "DELETE", path, ""); code != 202 {
			t.Errorf("%s: remove %d %s", c.why, code, out)
		}
		if n := built.Load() - clients; n != 0 {
			t.Errorf("%s: the read and the removal built %d cluster clients", c.why, n)
		}
		e.h.retireFunctionDomains(e.ctx, "svc")
		if n := e.bindings(); n != 0 {
			t.Fatalf("%s: %d bindings left", c.why, n)
		}
		c.back()
	}
	if out := logs.String(); strings.Contains(out, secret) || !strings.Contains(out, "reason=PROVIDER_CLIENT") {
		t.Errorf("the log of a provider that cannot be opened: %s", out)
	}
	e.h.SetCertificateOrders(nil)
	if code, _ := e.raw("owner-p", "POST", path, addDomain); code != 503 || e.bindings() != 0 {
		t.Errorf("add without a certificate authority: %d", code)
	}
}

// The service a project reads names the public zone and the custom domains only where that project has them.
func TestFunctionDomainOfferInTheService(t *testing.T) {
	e, _, _ := domainAPI(t)
	offer := func(sub, project string) (zone, domains any) {
		t.Helper()
		code, body := e.raw(sub, "GET", "/project/"+project+"/service", "")
		var env struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &env); err != nil || code != 200 {
			t.Fatalf("services of %s: %d %s", project, code, body)
		}
		if strings.Contains(body, "allowedProjects") || strings.Contains(body, "publicEdge") || strings.Contains(body, "192.0.2.1") {
			t.Errorf("the service shows the provider's settings: %s", body)
		}
		for _, svc := range env.Data {
			if f, ok := svc["functions"].(map[string]any); ok {
				return f["publicDomain"], f["customDomains"]
			}
		}
		t.Fatalf("project %s is offered no functions: %s", project, body)
		return nil, nil
	}
	if zone, domains := offer("owner-p", "p"); zone != "edge.example.net" || domains != true {
		t.Errorf("a project on the list: %v %v", zone, domains)
	}
	if zone, domains := offer("owner-foreign", "foreign"); zone != nil || domains != nil {
		t.Errorf("a project off the list: %v %v", zone, domains)
	}
	orders := e.h.certOrders
	e.h.SetCertificateOrders(nil)
	if zone, domains := offer("owner-p", "p"); zone != "edge.example.net" || domains != nil {
		t.Errorf("without a certificate authority: %v %v", zone, domains)
	}
	e.h.SetCertificateOrders(orders)
	e.set(pgdoc.M{"publicEdge": nil})
	if zone, domains := offer("owner-p", "p"); zone != nil || domains != nil {
		t.Errorf("without a public edge: %v %v", zone, domains)
	}
}
