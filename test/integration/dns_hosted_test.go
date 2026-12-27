//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames/cftest"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const cfRead = "read0123456789read0123456789read01234567" // sees example.org and may not write

// hostedProvider is the kind of provider as the documentation has it.
func hostedProvider(name string) pgdoc.M {
	return pgdoc.M{"_id": name, "name": name, "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "dns-hosted", "region": "az1", "services": pgdoc.M{"dns": pgdoc.M{"az1": true}}}}
}

// hostedFixture is a site with the provider kind dns-hosted, bound to the projects pa and pb, and one account at Cloudflare.
type hostedFixture struct {
	*sbxFixture
	cf    *cftest.Server
	creds *dnsnames.Credentials
	admin func(method, path, body string) (int, string)
}

func newHostedFixture(t *testing.T) *hostedFixture {
	f := &hostedFixture{sbxFixture: newSbxFixture(t, nil), cf: cftest.New(t)}
	for _, token := range []string{cfGood, cfNext} {
		f.cf.Tokens[token] = cftest.Token{Zones: []string{"z1", "z2"}}
	}
	f.cf.Tokens[cfRead] = cftest.Token{Zones: []string{"z1"}, ReadOnly: true}
	f.cf.Zones = append(f.cf.Zones, cftest.Zone{ID: "z2", Name: "example.net", Status: "pending", NameServers: []string{"cy.ns.example.com"}})
	f.cf.Records["z1"] = []cftest.Record{{ID: "w1", Type: "A", Name: "www.example.org", Content: "192.0.2.9", TTL: 1, Proxied: true}}
	keys, err := textcrypt.NewBlobKeys("default-v1", map[string]string{"default-v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	f.creds = dnsnames.NewCredentials(f.db.C("dnsCredential"), keys)
	f.creds.Endpoint = f.cf.URL
	if err := f.creds.Store.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.h.DNSNames().EnsureTable(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.h.SetDNSOwnership(f.db.C("dns_ownership"))
	f.h.SetDNSCredentials(f.creds)

	h := admin.NewHandler(admin.NewRepo(f.db), nil, nil, nil, nil, nil, nil, nil, audit.NewService(audit.NewRepo(f.db), slog.Default()), nil, "", "https://id.example.org", "admin")
	h.SetDNSCredentials(f.creds)
	r := chi.NewRouter()
	h.Routes(r)
	f.admin = func(method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{SigV4KeyID: "op"})))
		return w.Code, w.Body.String()
	}
	mustInsert(t, f.db, "externalService", hostedProvider("hosted"))
	for _, p := range []string{"pa", "pb"} {
		if _, err := f.db.C("project").PushToArray(t.Context(), pgdoc.M{"_id": p}, "services", pgdoc.M{"serviceId": "hosted", "provider": "dns-hosted", "region": "az1"}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *hostedFixture) call(sub, method, path string, body any) (int, string) {
	f.t.Helper()
	raw, _ := json.Marshal(body)
	return f.do(sub, method, path, string(raw))
}

func hostedData[T any](t *testing.T, code int, body string) T {
	t.Helper()
	var env struct{ Data T }
	if err := json.Unmarshal([]byte(body), &env); err != nil || code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	return env.Data
}

func (f *hostedFixture) token(sub, proj, name, token string) string {
	f.t.Helper()
	code, out := f.call(sub, http.MethodPost, "/project/"+proj+"/dns-credentials", map[string]string{"name": name, "provider": "cloudflare", "token": token})
	return hostedData[dnsCredView](f.t, code, out).ID
}

func (f *hostedFixture) connect(sub, proj, name, cred string) (int, string) {
	return f.call(sub, http.MethodPost, "/project/"+proj+"/cloud", map[string]any{"type": "DNS_ZONE", "data": map[string]any{"name": name, "credentialId": cred}})
}

func (f *hostedFixture) zone(id string) map[string]any {
	f.t.Helper()
	cr := f.row(id)
	if cr == nil {
		return nil
	}
	z, _ := cr.Data["zone"].(map[string]any)
	return z
}

func (f *hostedFixture) member(sub string, permissions ...string) {
	f.t.Helper()
	id := pgdoc.NewID()
	for table, doc := range map[string]pgdoc.M{
		"users":                {"sub": sub, "email": sub + "@example.org"},
		"roleDefinition":       {"_id": id, "organizationId": "oa", "name": sub, "permissions": permissions},
		"organization_members": {"_id": "om-" + sub, "organizationId": "oa", "sub": sub, "roles": []string{sub}},
	} {
		if _, err := f.db.C(table).InsertOne(f.t.Context(), doc); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := f.db.C("project").PushToArray(f.t.Context(), pgdoc.M{"_id": "pa"}, "memberships", pgdoc.M{"sub": sub, "role": project.RoleMember}); err != nil {
		f.t.Fatal(err)
	}
}

// A project connects a domain it has at Cloudflare, edits it with the actions of every zone, and disconnects it: the domain and what is
// not the portal's stay there.
func TestConnectAZoneAtCloudflare(t *testing.T) {
	f := newHostedFixture(t)
	ctx := t.Context()
	before := f.cf.Dump("z1")
	cred := f.token(sbxA, "pa", "main", cfGood)
	reading := f.token(sbxA, "pa", "reading", cfRead)
	foreign := f.token(sbxB, "pb", "main", cfNext)
	f.member("zone-manager", rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceManage)
	f.member("zone-connector", rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceAPIAcc)

	for what, c := range map[string]struct {
		sub, name, cred string
		code            int
		want            string
	}{
		"with manage alone":              {"zone-manager", "example.org", cred, 403, ""},
		"a token that may only read":     {sbxA, "example.org", reading, 409, "may not change records of example.org"},
		"a token of another project":     {sbxA, "example.org", foreign, 404, "DNS token not found"},
		"a domain the token cannot see":  {sbxA, "example.com", cred, 409, "does not see a domain that holds example.com"},
		"a name inside a domain":         {sbxA, "shop.example.org", cred, 400, "part of the domain example.org"},
		"a wildcard":                     {sbxA, "*.example.org", cred, 400, "Send the domain as name"},
		"no domain":                      {sbxA, "", cred, 400, "Send the domain as name"},
		"no token, and so no way to ask": {sbxA, "example.org", "", 0, ""},
	} {
		code, out := f.connect(c.sub, "pa", c.name, c.cred)
		if c.code == 0 { // names no provider either: the default one of the project refuses it
			if code == http.StatusOK {
				t.Errorf("%s: %s", what, out)
			}
			continue
		}
		if code != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d %s", what, code, out)
		}
	}
	if got := f.cf.Dump("z1"); got != before {
		t.Errorf("a refused connect left something:\n%s", got)
	}

	// api_access connects, also without manage. It opens no other create, and no edit of a record.
	if code, out := f.call("zone-connector", http.MethodPost, "/project/pa/cloud", map[string]any{"type": "SANDBOX", "data": map[string]any{"template": "python"}}); code != http.StatusForbidden {
		t.Errorf("another create with api_access alone: %d %s", code, out)
	}
	if code, out := f.call("zone-connector", http.MethodPost, "/project/pa/cloud?serviceId=sbx", map[string]any{"type": "DNS_ZONE", "data": map[string]any{"name": "example.org", "credentialId": cred}}); code != http.StatusForbidden {
		t.Errorf("a connect that names another provider, with api_access alone: %d %s", code, out)
	}
	code, out := f.connect("zone-connector", "pa", "Example.ORG.", cred)
	made := hostedData[cloud.CloudResource](t, code, out)
	if z := f.zone(made.ID); made.ServiceID != "hosted" || made.ExternalID != "z1/pa" || z["name"] != "example.org." || z["status"] != "ACTIVE" || z["backend"] != "cloudflare" || fmt.Sprint(z["nameservers"]) != "[ada.ns.example.com bob.ns.example.com]" {
		t.Fatalf("the zone: %+v", made)
	}
	// Another project of the same firm: its own row, and the first one stays.
	code, out = f.connect(sbxB, "pb", "example.org", foreign)
	other := hostedData[cloud.CloudResource](t, code, out)
	if other.ID == made.ID || f.row(made.ID) == nil || f.row(made.ID).ProjectID != "pa" {
		t.Errorf("the second project took the row of the first: %+v", f.row(made.ID))
	}

	// New connections are closed. Records, a change of token and disconnect still work.
	if code, out := f.admin(http.MethodPut, "/admin/service/hosted/offer", `{"service":"dns","offered":false}`); code != http.StatusOK {
		t.Fatalf("close DNS: %d %s", code, out)
	}
	calls := len(f.cf.Calls)
	if code, out := f.connect(sbxA, "pa", "example.net", cred); code != http.StatusForbidden || !strings.Contains(out, "not offered") || len(f.cf.Calls) != calls {
		t.Fatalf("new zone while closed: %d %s, %d provider calls", code, out, len(f.cf.Calls)-calls)
	}

	// The same actions as for any zone, for whoever may manage the project's resources.
	path := "/project/pa/cloud/" + made.ID
	if code, out := f.call("zone-connector", http.MethodPost, path+"/action", map[string]any{"action": "DELETE_RECORD", "data": map[string]any{"name": "www", "type": "A"}}); code != http.StatusForbidden {
		t.Errorf("an edit with api_access alone: %d %s", code, out)
	}
	if code, out := f.call("zone-connector", http.MethodDelete, "/project/pa/cloud/"+other.ID, nil); code < 400 || f.row(other.ID) == nil {
		t.Errorf("the disconnect of a zone of another project: %d %s", code, out)
	}
	action := func(sub, act string, data map[string]any) (int, string) {
		return f.call(sub, http.MethodPost, path+"/action", map[string]any{"action": act, "data": data})
	}
	if code, out := action("zone-manager", "SET_RECORD", map[string]any{"name": "www", "type": "A", "records": []string{"192.0.2.9", "192.0.2.10"}}); code != http.StatusOK {
		t.Errorf("set: %d %s", code, out)
	}
	code, out = f.call("zone-manager", http.MethodGet, path+"/records", nil)
	if sets := hostedData[[]dnsnames.Set](t, code, out); len(sets) != 1 || len(sets[0].Records) != 2 || !sets[0].Records[1].Proxied || !strings.HasPrefix(f.cf.Dump("z1"), "new") {
		t.Errorf("records: %s\n%s", out, f.cf.Dump("z1"))
	}
	if code, out := action(sbxB, "LIST_RECORDS", nil); code == http.StatusOK {
		t.Errorf("another customer reads through the first one's row: %s", out)
	}
	if code, out := action("zone-manager", "SET_RECORD", map[string]any{"name": "www", "type": "A", "records": []string{"192.0.2.9"}}); code != http.StatusOK || f.cf.Dump("z1") != before {
		t.Errorf("back: %d %s\n%s", code, out, f.cf.Dump("z1"))
	}

	// What the portal writes for the project, and the refusal to delete the token that is in use.
	items, err := f.h.DNSNames().Ensure(ctx, "pa", "app/1", []dnsnames.Want{{FQDN: "app.example.org", Type: "A", Values: []string{"192.0.2.1"}}})
	if err != nil || items[0].State != dnsnames.Ready || !strings.Contains(f.cf.Dump("z1"), "app.example.org A 300 192.0.2.1") {
		t.Fatalf("a record of the portal: %+v %v", items, err)
	}
	if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/dns-credentials/"+cred, nil); code != http.StatusConflict || !strings.Contains(out, "example.org is opened with this token") {
		t.Errorf("delete of a token in use: %d %s", code, out)
	}
	// Connected again with another token: the same row, and the old token is free.
	second := f.token(sbxA, "pa", "second", cfNext)
	code, out = f.connect(sbxA, "pa", "example.org", second)
	if again := hostedData[cloud.CloudResource](t, code, out); again.ID != made.ID || f.zone(made.ID)["credentialId"] != second {
		t.Errorf("connected again: %+v", again)
	}
	if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/dns-credentials/"+cred, nil); code != http.StatusOK {
		t.Errorf("delete of the old token: %d %s", code, out)
	}

	if code, out := f.call("zone-manager", http.MethodDelete, path, nil); code != http.StatusForbidden || f.row(made.ID) == nil {
		t.Errorf("disconnect with manage alone: %d %s", code, out)
	}
	f.cf.Set(func(s *cftest.Server) { s.Down = true })
	if code, out := f.call(sbxA, http.MethodDelete, path, nil); code != http.StatusBadGateway || f.row(made.ID) == nil {
		t.Errorf("disconnect while Cloudflare is down: %d %s", code, out)
	}
	f.cf.Set(func(s *cftest.Server) { s.Down = false })
	if code, out := f.call("zone-connector", http.MethodDelete, path, nil); code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("disconnect with api_access alone: %d %s", code, out)
	}
	if f.row(made.ID) != nil || f.row(other.ID) == nil || f.cf.Dump("z1") != before {
		t.Errorf("after the disconnect: row %v, other %v, zone\n%s", f.row(made.ID), f.row(other.ID), f.cf.Dump("z1"))
	}
	if l, err := f.h.DNSNames().List(ctx, "pa"); err != nil || len(l) != 1 || l[0].State != dnsnames.Waiting {
		t.Errorf("the name is not a to-do: %+v %v", l, err)
	}
	if slices.ContainsFunc(f.cf.Calls, func(c string) bool {
		return strings.HasPrefix(c, "DELETE /zones/") && !strings.Contains(c, "dns_records")
	}) {
		t.Error("a zone was deleted at Cloudflare")
	}
}

func TestConnectingNeedsRecordAccessBeforeTheProbe(t *testing.T) {
	f := newHostedFixture(t)
	id := f.token(sbxA, "pa", "main", cfGood)
	code, out := f.admin(http.MethodPost, "/admin/dns-credentials", `{"name":"main","provider":"cloudflare","fields":{"token":"`+cfNext+`"}}`)
	site := hostedData[dnsCredView](t, code, out).ID
	if _, check, err := f.creds.Check(t.Context(), "pa", id, "example.org"); err != nil || !check.OK {
		t.Fatal("could not establish a write proof")
	}
	// Even a driver with an editor cannot connect a zone without the records level.
	old := dnsnames.Providers[0].Levels
	t.Cleanup(func() { dnsnames.Providers[0].Levels = old })
	dnsnames.Providers[0].Levels = []string{"certificates"}
	f.cf.Set(func(s *cftest.Server) { s.OnRecord = func() { t.Error("wrote a probe before checking the level") } })
	if _, err := f.creds.Zone(t.Context(), "pa", id, "z1", "example.org"); !errors.Is(err, dnsnames.ErrToken) {
		t.Error("opened the editor with a certificates-only token")
	}
	if err := f.db.WithTx(t.Context(), func(ctx context.Context) error { return f.creds.Hold(ctx, "pa", id, "z1") }); err == nil {
		t.Error("a previous write proof was enough to connect a zone")
	}
	if code, _ := f.connect(sbxA, "pa", "example.org", id); code != http.StatusBadRequest {
		t.Errorf("project connect: %d", code)
	}
	if code, _ := f.admin(http.MethodPut, "/admin/service/hosted", `{"config":{"siteZone":"apps.example.org","credentialId":"`+site+`"}}`); code != http.StatusBadRequest {
		t.Errorf("site connect: %d", code)
	}
}

// The limit of zones counts connected ones, and connecting one again is none more.
func TestConnectedZonesCount(t *testing.T) {
	f := newHostedFixture(t)
	cred := f.token(sbxA, "pa", "main", cfGood)
	code, out := f.connect(sbxA, "pa", "example.org", cred)
	hostedData[cloud.CloudResource](t, code, out)
	for i := range 49 {
		mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": fmt.Sprintf("z%d", i), "projectId": "pa", "serviceId": "gone", "externalId": fmt.Sprintf("z%d.example.com.", i), "type": cloud.TypeDNSZone})
	}
	if code, out := f.connect(sbxA, "pa", "example.net", cred); code != http.StatusConflict || !strings.Contains(out, "50 is the most") {
		t.Errorf("the 51st zone: %d %s", code, out)
	}
	if code, out := f.connect(sbxA, "pa", "example.org", cred); code != http.StatusOK {
		t.Errorf("a zone connected again at the limit: %d %s", code, out)
	}
}

// The sync brings the state of connected zones up to date, and no answer of Cloudflare takes a row away.
func TestSyncKeepsConnectedZones(t *testing.T) {
	f := newHostedFixture(t)
	cred := f.token(sbxA, "pa", "main", cfGood)
	other := f.token(sbxB, "pb", "main", cfNext)
	code, out := f.connect(sbxA, "pa", "example.net", cred)
	id := hostedData[cloud.CloudResource](t, code, out).ID
	code, out = f.connect(sbxB, "pb", "example.org", other)
	second := hostedData[cloud.CloudResource](t, code, out).ID
	job := syncjob.New(project.NewRepo(f.db), f.es, f.rows, nil).WithHostedZones(f.h.RefreshHostedZones)
	run := func(what, want string) {
		t.Helper()
		f.cf.Set(func(s *cftest.Server) { s.Calls = nil })
		if _, err := job.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if z := f.zone(id); z["status"] != want || z["name"] != "example.net." || f.zone(second)["status"] != "ACTIVE" {
			t.Errorf("%s: %v and %v", what, z, f.zone(second))
		}
	}
	if z := f.zone(id); z["status"] != "PENDING" {
		t.Errorf("a domain whose name servers are elsewhere: %v", z)
	}
	f.cf.Set(func(s *cftest.Server) { s.Zones[1].Status = "active" })
	run("moved to Cloudflare", "ACTIVE")
	f.cf.Set(func(s *cftest.Server) { s.Tokens[cfGood] = cftest.Token{Zones: []string{"z1"}} })
	run("a token for less", "NO_ACCESS")
	f.cf.Set(func(s *cftest.Server) { s.Tokens[cfGood] = cftest.Token{Zones: []string{"z1", "z2"}} })
	run("the token sees it again", "ACTIVE")
	f.cf.Set(func(s *cftest.Server) { s.Down = true })
	run("Cloudflare down", "ACTIVE")
	if len(f.cf.Calls) != 1 {
		t.Errorf("Cloudflare was asked %d times in a run in which it does not answer", len(f.cf.Calls))
	}
	f.cf.Set(func(s *cftest.Server) { s.Down = false; delete(s.Tokens, cfGood) })
	run("a withdrawn token", "NO_ACCESS")
	if code, out := f.call(sbxA, http.MethodGet, "/project/pa/cloud/"+id+"/records", nil); code != http.StatusConflict || !strings.Contains(out, "Enter a new token") {
		t.Errorf("records with a withdrawn token: %d %s", code, out)
	}
	// A new token in place of the old one is all it needs: the state is right at once. A new name alone says nothing about it.
	put := func(body map[string]string) {
		t.Helper()
		if code, out := f.call(sbxA, http.MethodPut, "/project/pa/dns-credentials/"+cred, body); code != http.StatusOK {
			t.Fatalf("%d %s", code, out)
		}
	}
	put(map[string]string{"name": "renamed"})
	if z := f.zone(id); z["status"] != "NO_ACCESS" {
		t.Errorf("after a new name: %v", z)
	}
	put(map[string]string{"token": cfNext})
	if z := f.zone(id); z["status"] != "ACTIVE" || z["credentialId"] != cred {
		t.Errorf("after a new token: %v", z)
	}
	// What says nothing of the token changes no state, and the other zones are still asked for.
	f.cf.Set(func(s *cftest.Server) { s.Fault = &cftest.Fault{Status: 400, Code: 9999} })
	run("an error of another kind", "ACTIVE")
	// An answer about a token that the zone is not opened with any more says nothing of the zone.
	if changed, err := f.rows.SetHostedZoneState(t.Context(), id, "another", "NO_ACCESS", nil); changed || err != nil || f.zone(id)["status"] != "ACTIVE" {
		t.Errorf("the state by another token: %t %v, %v", changed, err, f.zone(id))
	}
	f.cf.Set(func(s *cftest.Server) { s.Fault = nil })
}

// The end of a project takes its records and its token, and leaves the domain.
func TestTeardownLeavesTheZoneAtCloudflare(t *testing.T) {
	f := newHostedFixture(t)
	ctx, before := t.Context(), f.cf.Dump("z1")
	cred := f.token(sbxA, "pa", "main", cfGood)
	code, out := f.connect(sbxA, "pa", "example.org", cred)
	id := hostedData[cloud.CloudResource](t, code, out).ID
	if _, err := f.h.DNSNames().Ensure(ctx, "pa", "app/1", []dnsnames.Want{{FQDN: "app.example.org", Type: "A", Values: []string{"192.0.2.1"}}}); err != nil {
		t.Fatal(err)
	}
	f.cf.Set(func(s *cftest.Server) { s.Down = true })
	if err := f.h.TeardownProject(ctx, "pa"); err == nil || f.row(id) == nil {
		t.Errorf("a teardown while Cloudflare is down: %v", err)
	}
	if n, _ := f.creds.Store.Count(ctx, pgdoc.M{"projectId": "pa"}); n != 1 {
		t.Error("the token went before the zone it opens")
	}
	f.cf.Set(func(s *cftest.Server) { s.Down = false })
	if err := f.h.TeardownProject(ctx, "pa"); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if n, _ := f.creds.Store.Count(ctx, pgdoc.M{"projectId": "pa"}); n != 0 || f.row(id) != nil || f.cf.Dump("z1") != before {
		t.Errorf("after the teardown: %d tokens, row %v, zone\n%s", n, f.row(id), f.cf.Dump("z1"))
	}
}

// The site's own zone inside a larger domain: checked when it is saved, opened with the site's token, and closed to every project that
// has the same domain. Without it the provider only lets projects connect theirs.
func TestSiteZoneInsideALargerDomain(t *testing.T) {
	f := newHostedFixture(t)
	ctx := t.Context()
	names := f.h.DNSNames()
	if p, err := names.Places(ctx, dnsnames.Site); err != nil || len(p) != 0 {
		t.Errorf("a site that set nothing has zones: %+v %v", p, err)
	}
	code, out := f.admin(http.MethodPost, "/admin/dns-credentials", `{"name":"main","provider":"cloudflare","token":"`+cfNext+`"}`)
	cred := hostedData[dnsCredView](t, code, out).ID
	code, out = f.admin(http.MethodPost, "/admin/dns-credentials", `{"name":"reading","provider":"cloudflare","token":"`+cfRead+`"}`)
	reading := hostedData[dnsCredView](t, code, out).ID
	save := func(config string) (int, string) {
		return f.admin(http.MethodPut, "/admin/service/hosted", `{"config":`+config+`}`)
	}
	for config, want := range map[string]string{
		`{"siteZone":"apps.example.org"}`:                                        "needs config.credentialId",
		`{"credentialId":"` + cred + `"}`:                                        "needs config.credentialId",
		`{"siteZone":"*.example.org","credentialId":"` + cred + `"}`:             "is a domain name",
		`{"siteZone":"apps.example.com","credentialId":"` + cred + `"}`:          "does not see a domain that holds apps.example.com",
		`{"siteZone":"apps.example.org","credentialId":"` + reading + `"}`:       "may not change records of example.org",
		`{"provider":"powerdns"}`:                                                "cannot change",
		`{"siteZone":"apps.example.org","credentialId":"` + pgdoc.NewID() + `"}`: "DNS token not found",
	} {
		if code, out := save(config); code < 400 || code >= 500 || !strings.Contains(out, want) {
			t.Errorf("%s: %d %s", config, code, out)
		}
	}
	if code, out := save(`{"siteDomain":{"zoneId":"sent"}}`); code != http.StatusOK || strings.Contains(out, "sent") {
		t.Errorf("where the zone is, taken from a request: %d %s", code, out)
	}
	if code, out := save(`{"siteZone":"Apps.Example.org.","credentialId":"` + cred + `","siteDomain":{"zoneId":"sent"}}`); code != http.StatusOK || !strings.Contains(out, `"zoneId":"z1"`) || !strings.Contains(out, `"siteZone":"apps.example.org"`) {
		t.Fatalf("save: %d %s", code, out)
	}
	// Any other save asks Cloudflare nothing and keeps where the zone is.
	f.cf.Set(func(s *cftest.Server) { s.Down = true })
	if code, out := save(`{"siteZone":"apps.example.org","credentialId":"` + cred + `","attachToNewProjects":false}`); code != http.StatusOK || !strings.Contains(out, `"zoneId":"z1"`) {
		t.Errorf("another save: %d %s", code, out)
	}
	f.cf.Set(func(s *cftest.Server) { s.Down = false })
	if code, out := f.admin(http.MethodDelete, "/admin/dns-credentials/"+cred, ""); code != http.StatusConflict || !strings.Contains(out, "opens the site zone") {
		t.Errorf("delete of the site's token: %d %s", code, out)
	}
	if code, out := f.admin(http.MethodDelete, "/admin/dns-credentials/"+reading, ""); code != http.StatusOK {
		t.Errorf("delete of a token that nothing uses: %d %s", code, out)
	}

	mine := f.token(sbxA, "pa", "main", cfGood)
	code, out = f.connect(sbxA, "pa", "example.org", mine)
	row := hostedData[cloud.CloudResource](t, code, out)
	want := func(name, v string) []dnsnames.Want {
		return []dnsnames.Want{{FQDN: name, Type: "A", Values: []string{v}, TTL: 60}}
	}
	if items, err := names.Ensure(ctx, dnsnames.Site, "server/1", want("shop.apps.example.org", "192.0.2.5")); err != nil || items[0].State != dnsnames.Ready {
		t.Fatalf("the site: %+v %v", items, err)
	}
	before := f.cf.Dump("z1")
	if items, err := names.Ensure(ctx, "pa", "app/1", want("x.apps.example.org", "192.0.2.6")); err != nil || items[0].State != dnsnames.Conflict {
		t.Errorf("a project below the site's zone: %+v %v", items, err)
	}
	for _, data := range []map[string]any{{"name": "shop.apps", "type": "A", "records": []string{"192.0.2.6"}}, {"name": "apps", "type": "NS", "records": []string{"ns.example.com"}}} {
		if code, out := f.call(sbxA, http.MethodPost, "/project/pa/cloud/"+row.ID+"/action", map[string]any{"action": "SET_RECORD", "data": data}); code != http.StatusConflict || !strings.Contains(out, "belong to this cloud") {
			t.Errorf("an edit of %v: %d %s", data, code, out)
		}
	}
	if got := f.cf.Dump("z1"); got != before {
		t.Errorf("the project changed the site's names:\n%s", got)
	}
	// The sweep serves the site too, and a project that ends takes nothing of it along.
	names.Sweep(ctx, dnsnames.InInternet)
	if err := f.h.TeardownProject(ctx, "pa"); err != nil {
		t.Fatal(err)
	}
	if got := f.cf.Dump("z1"); got != before {
		t.Errorf("after the end of the project:\n%s", got)
	}
}

// A connect that began before its project was suspended is refused when it is stored, and a disconnected zone is not written by
// work that began before.
func TestConnectAndDisconnectWhileSomethingRuns(t *testing.T) {
	f := newHostedFixture(t)
	ctx, before := t.Context(), f.cf.Dump("z1")
	cred := f.token(sbxA, "pa", "main", cfGood)
	places, err := func() ([]dnsnames.Place, error) {
		code, out := f.connect(sbxA, "pa", "example.org", cred)
		hostedData[cloud.CloudResource](t, code, out)
		return f.h.DNSNames().Places(ctx, "pa")
	}()
	if err != nil || len(places) != 1 {
		t.Fatalf("%+v %v", places, err)
	}
	rows, _ := f.rows.FindByProjectAndType(ctx, "pa", cloud.TypeDNSZone)
	late := dnsnames.NewEngine(f.db.C("dns_name"), func(ctx context.Context, project string) ([]dnsnames.Place, error) {
		if f.row(rows[0].ID) != nil { // the zone goes after it was looked up
			if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/cloud/"+rows[0].ID, nil); code >= 300 {
				t.Errorf("disconnect: %d %s", code, out)
			}
			return places, nil
		}
		return f.h.DNSNames().Places(ctx, project)
	}, func(context.Context, string) ([]string, error) { return nil, nil })
	items, err := late.Ensure(ctx, "pa", "app/1", []dnsnames.Want{{FQDN: "app.example.org", Type: "A", Values: []string{"192.0.2.1"}}})
	if err != nil || items[0].State == dnsnames.Ready || f.cf.Dump("z1") != before {
		t.Errorf("written after the disconnect: %+v %v\n%s", items, err, f.cf.Dump("z1"))
	}

	suspended := false
	f.cf.Set(func(s *cftest.Server) {
		s.OnRecord = func() {
			if !suspended {
				suspended = true
				if _, err := f.db.C("project").SetByID(context.Background(), "pa", pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
					t.Error(err)
				}
			}
		}
	})
	if code, out := f.connect(sbxA, "pa", "example.org", cred); code != http.StatusConflict || !suspended {
		t.Errorf("connected although the project was suspended meanwhile: %d %s", code, out)
	}
	if n, _ := f.rows.FindByProjectAndType(ctx, "pa", cloud.TypeDNSZone); len(n) != 0 {
		t.Errorf("%d zones of a suspended project", len(n))
	}
}

// The way of an operator: add the provider with the documented request, attach a project that exists, and let a new one get it by itself.
// Then a customer finds DNS in his menu, with a location for it, and connects a domain.
func TestSwitchingOnZonesAtCloudflare(t *testing.T) {
	f := newHostedFixture(t)
	ctx := t.Context()
	if _, err := f.db.C("externalService").DeleteByID(ctx, "hosted"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"pa", "pb"} {
		if _, err := f.db.C("project").SetByID(ctx, p, pgdoc.M{"services": []any{pgdoc.M{"serviceId": "sbx", "provider": "sandbox", "region": "az1"}}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	dns := func(proj string) (menu bool, locations []string) {
		t.Helper()
		code, out := f.call(sbxA, http.MethodGet, "/init/"+proj, nil)
		init := hostedData[struct {
			Menu struct{ Items map[string]any }
		}](t, code, out)
		_, menu = init.Menu.Items["dns"]
		code, out = f.call(sbxA, http.MethodGet, "/project/"+proj+"/resource-types", nil)
		for _, l := range hostedData[[]struct {
			Provider, Region string
			ResourceTypes    []string
		}](t, code, out) {
			if slices.Contains(l.ResourceTypes, cloud.TypeDNSZone) {
				locations = append(locations, l.Provider+" "+l.Region)
			}
		}
		return menu, locations
	}
	if menu, l := dns("pa"); menu || len(l) != 0 {
		t.Errorf("a site without the provider: menu %t, %q", menu, l)
	}

	docs, err := os.ReadFile("../../docs/cloud-integration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, request, _ := strings.Cut(string(docs), "### Domains at Cloudflare")
	_, request, _ = strings.Cut(request, "```json\n")
	request, _, _ = strings.Cut(request, "```")
	code, out := f.admin(http.MethodPost, "/admin/service", request)
	id := hostedData[struct{ ID string }](t, code, out).ID
	es, err := f.es.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.CanAttach(es); err != nil { // what the attach to many projects asks first
		t.Error(err)
	}
	if got, err := f.h.AttachByOperator(ctx, "pa", es); err != nil || got != project.AttachAttached {
		t.Fatalf("attach: %s %v", got, err)
	}
	mustInsert(t, f.db, "project", pgdoc.M{"_id": "pc", "name": "pc", "organizationId": "oa", "status": project.StatusDisabled, "memberships": []pgdoc.M{{"sub": sbxA, "role": project.RoleOwner}}})
	fresh, err := f.projs.FindByID(ctx, "pc")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.EnableAndBootstrap(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"pa", "pc"} {
		if menu, l := dns(p); !menu || !slices.Equal(l, []string{"dns-hosted pve"}) {
			t.Errorf("%s: menu %t, %q", p, menu, l)
		}
		code, out := f.connect(sbxA, p, "example.org", f.token(sbxA, p, "main", cfGood))
		if z := hostedData[cloud.CloudResource](t, code, out); z.ServiceID != id || z.Region != "pve" {
			t.Errorf("%s: %+v", p, z)
		}
	}
	// The sync asks for the state of the zones only where the service is on.
	job := syncjob.New(project.NewRepo(f.db), f.es, f.rows, nil).WithHostedZones(f.h.RefreshHostedZones)
	f.cf.Set(func(s *cftest.Server) { s.Zones[0].Status = "pending" })
	if _, err := job.Run(ctx); err != nil {
		t.Fatal(err)
	}
	rows, _ := f.rows.FindByProjectAndType(ctx, "pc", cloud.TypeDNSZone)
	if len(rows) != 1 || f.zone(rows[0].ID)["status"] != "PENDING" {
		t.Errorf("after a sync: %+v", rows)
	}
}

// Of two providers of this kind a project connects a domain with one. With two connections the end of one would take out what the other
// still needs.
func TestOneConnectionForEachDomain(t *testing.T) {
	f := newHostedFixture(t)
	mustInsert(t, f.db, "externalService", hostedProvider("hosted2"))
	if _, err := f.db.C("project").PushToArray(t.Context(), pgdoc.M{"_id": "pa"}, "services", pgdoc.M{"serviceId": "hosted2", "provider": "dns-hosted", "region": "az1"}); err != nil {
		t.Fatal(err)
	}
	first, second := f.token(sbxA, "pa", "main", cfGood), f.token(sbxA, "pa", "second", cfNext)
	at := func(service, cred string) (int, string) {
		return f.call(sbxA, http.MethodPost, "/project/pa/cloud?serviceId="+service, map[string]any{"type": "DNS_ZONE", "data": map[string]any{"name": "example.org", "credentialId": cred}})
	}
	code, out := at("hosted2", first)
	made := hostedData[cloud.CloudResource](t, code, out)
	if code, out := at("hosted", second); code != http.StatusConflict || !strings.Contains(out, "connected already, by the provider hosted2") {
		t.Errorf("a second connection: %d %s", code, out)
	}
	code, out = at("hosted2", second)
	if again := hostedData[cloud.CloudResource](t, code, out); again.ID != made.ID || f.zone(made.ID)["credentialId"] != second {
		t.Errorf("another token for the first one: %+v", again)
	}
	if rows, _ := f.rows.FindByProjectAndType(t.Context(), "pa", cloud.TypeDNSZone); len(rows) != 1 {
		t.Errorf("%d zones", len(rows))
	}
}

// A replica without the key, or with another one, cannot read a token. That says nothing about the token: nothing is given up.
func TestATokenThatCannotBeReadNow(t *testing.T) {
	f := newHostedFixture(t)
	ctx, before := t.Context(), f.cf.Dump("z1")
	cred := f.token(sbxA, "pa", "main", cfGood)
	code, out := f.connect(sbxA, "pa", "example.org", cred)
	id := hostedData[cloud.CloudResource](t, code, out).ID
	if _, err := f.h.DNSNames().Ensure(ctx, "pa", "app/1", []dnsnames.Want{{FQDN: "app.example.org", Type: "A", Values: []string{"192.0.2.1"}}}); err != nil {
		t.Fatal(err)
	}
	other, err := textcrypt.NewBlobKeys("other", map[string]string{"other": strings.Repeat("o", 32)})
	if err != nil {
		t.Fatal(err)
	}
	keys := f.creds.Keys
	for what, broken := range map[string]func(){
		"no key": func() { f.creds.Keys = nil }, "another key": func() { f.creds.Keys = other },
		"an error of the provider": func() { f.cf.Set(func(s *cftest.Server) { s.Fault = &cftest.Fault{Status: 400, Code: 9999} }) },
	} {
		broken()
		if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/cloud/"+id, nil); code < 500 || f.row(id) == nil {
			t.Errorf("%s: disconnect %d %s", what, code, out)
		}
		if err := f.h.TeardownProject(ctx, "pa"); err == nil || f.row(id) == nil {
			t.Errorf("%s: teardown %v", what, err)
		}
		if n, _ := f.creds.Store.Count(ctx, pgdoc.M{"projectId": "pa"}); n != 1 {
			t.Errorf("%s: the token went", what)
		}
		if _, err := f.h.RefreshHostedZones(ctx, "pa", "hosted"); err == nil || f.zone(id)["status"] != "ACTIVE" {
			t.Errorf("%s: refresh %v, %v", what, err, f.zone(id))
		}
		f.creds.Keys = keys
		f.cf.Set(func(s *cftest.Server) { s.Fault = nil })
	}
	if err := f.h.TeardownProject(ctx, "pa"); err != nil || f.row(id) != nil || f.cf.Dump("z1") != before {
		t.Errorf("with the key again: %v\n%s", err, f.cf.Dump("z1"))
	}

	// The key is lost for good: the documented statement lets the deletion of the project finish.
	code, out = f.connect(sbxB, "pb", "example.org", f.token(sbxB, "pb", "main", cfNext))
	hostedData[cloud.CloudResource](t, code, out)
	f.creds.Keys = nil
	if err := f.h.TeardownProject(ctx, "pb"); err == nil {
		t.Error("the deletion did not wait")
	}
	docs, err := os.ReadFile("../../docs/cloud-integration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, statement, _ := strings.Cut(string(docs), "Put the id of the project in the place of `PROJECT`:")
	_, statement, _ = strings.Cut(statement, "```sql\n")
	statement, _, _ = strings.Cut(statement, "```")
	if tag, err := f.db.Pool.Exec(ctx, strings.ReplaceAll(statement, "PROJECT", "pb")); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("%s: %v %v", statement, tag, err)
	}
	if err := f.h.TeardownProject(ctx, "pb"); err != nil {
		t.Errorf("after the statement: %v", err)
	}
	if n, _ := f.creds.Store.Count(ctx, pgdoc.M{"projectId": "pb"}); n != 0 {
		t.Error("the token is left")
	}
}

// lockWaits waits until n sessions wait for an advisory lock in the database of the test.
func lockWaits(t *testing.T, db *pgdoc.DB, what string, n int) {
	t.Helper()
	waitFor(t, what, func() bool {
		var now int
		err := db.Pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())").Scan(&now)
		return err == nil && now >= n
	})
}

// holdLock takes an advisory lock as another replica would, until the test ends or free is called.
func holdLock(t *testing.T, db *pgdoc.DB, key string) (free func()) {
	t.Helper()
	free, ok, err := db.TryAdvisoryLock(t.Context(), key)
	if err != nil || !ok {
		t.Fatalf("lock %s: %t %v", key, ok, err)
	}
	t.Cleanup(free)
	return free
}

func (f *hostedFixture) waits(what string) { f.t.Helper(); lockWaits(f.t, f.db, what, 1) }

func (f *hostedFixture) hold(key string) (free func()) { f.t.Helper(); return holdLock(f.t, f.db, key) }

// The save of the site's zone waits for work in the zones, and stores nothing on the word of a check from before the wait: the token may
// be gone, or changed.
func TestTheSiteZoneAndItsTokenAreSavedTogether(t *testing.T) {
	f := newHostedFixture(t)
	ctx := t.Context()
	type answer struct {
		code int
		out  string
	}
	for what, save := range map[string]func(cred string) (int, string){
		"update": func(cred string) (int, string) {
			return f.admin(http.MethodPut, "/admin/service/hosted", `{"config":{"siteZone":"apps.example.org","credentialId":"`+cred+`"}}`)
		},
		"create": func(cred string) (int, string) {
			return f.admin(http.MethodPost, "/admin/service", `{"name":"new","config":{"provider":"dns-hosted","region":"az1","siteZone":"apps.example.org","credentialId":"`+cred+`"}}`)
		},
	} {
		for _, meanwhile := range []string{"deleted", "changed"} {
			code, out := f.admin(http.MethodPost, "/admin/dns-credentials", `{"name":"`+what+meanwhile+`","provider":"cloudflare","token":"`+cfNext+`"}`)
			cred := hostedData[dnsCredView](t, code, out).ID
			// Another replica works in a zone.
			free := f.hold(dnsnames.SiteNames)
			done := make(chan answer, 1)
			go func() { code, out := save(cred); done <- answer{code, out} }()
			f.waits("the save waits")
			if meanwhile == "deleted" {
				code, out = f.admin(http.MethodDelete, "/admin/dns-credentials/"+cred, "")
			} else {
				code, out = f.admin(http.MethodPut, "/admin/dns-credentials/"+cred, `{"token":"`+cfRead+`"}`)
			}
			if code != http.StatusOK {
				t.Fatalf("%s: the token is not %s: %d %s", what, meanwhile, code, out)
			}
			free()
			if a := <-done; a.code < 400 || a.code >= 500 {
				t.Errorf("%s with a token that was %s meanwhile: %d %s", what, meanwhile, a.code, a.out)
			}
			if n, err := f.db.C("externalService").Count(ctx, pgdoc.M{"config.credentialId": cred}); err != nil || n != 0 {
				t.Errorf("%s, token %s: stored all the same (%d, %v)", what, meanwhile, n, err)
			}
			if code, out := f.admin(http.MethodDelete, "/admin/dns-credentials/"+cred, ""); meanwhile == "changed" && code != http.StatusOK {
				t.Errorf("%d %s", code, out)
			}
		}
	}
}

// An edit that waits for the zone while the operator gives the site a name in it is refused when its turn comes.
func TestAnEditWaitsWhileTheSiteTakesANameInTheZone(t *testing.T) {
	f := newHostedFixture(t)
	before := f.cf.Dump("z1")
	code, out := f.admin(http.MethodPost, "/admin/dns-credentials", `{"name":"main","provider":"cloudflare","token":"`+cfNext+`"}`)
	cred := hostedData[dnsCredView](t, code, out).ID
	code, out = f.connect(sbxA, "pa", "example.org", f.token(sbxA, "pa", "main", cfGood))
	id := hostedData[cloud.CloudResource](t, code, out).ID
	free := f.hold("dns-zone:cloudflare/z1")
	edit := make(chan string, 1)
	go func() {
		code, out := f.call(sbxA, http.MethodPost, "/project/pa/cloud/"+id+"/action", map[string]any{"action": "SET_RECORD", "data": map[string]any{"name": "x.apps", "type": "A", "records": []string{"192.0.2.6"}}})
		edit <- fmt.Sprint(code, " ", out)
	}()
	time.Sleep(500 * time.Millisecond) // it has looked up the zone, and waits for its lock
	if code, out := f.admin(http.MethodPut, "/admin/service/hosted", `{"config":{"siteZone":"apps.example.org","credentialId":"`+cred+`"}}`); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, out)
	}
	free()
	if got := <-edit; !strings.HasPrefix(got, "409 ") || !strings.Contains(got, "belong to this cloud") || f.cf.Dump("z1") != before {
		t.Errorf("the edit: %s\n%s", got, f.cf.Dump("z1"))
	}
}

// A second disconnect waits for the zone while the first one ends and the project connects the domain again. The new connection stays, and
// so does what the portal looks after there.
func TestALateDisconnectThroughTheRoutes(t *testing.T) {
	f := newHostedFixture(t)
	ctx := t.Context()
	cred := f.token(sbxA, "pa", "main", cfGood)
	code, out := f.connect(sbxA, "pa", "example.org", cred)
	id := hostedData[cloud.CloudResource](t, code, out).ID
	if _, err := f.h.DNSNames().Ensure(ctx, "pa", "app/1", []dnsnames.Want{{FQDN: "app.example.org", Type: "A", Values: []string{"192.0.2.1"}}}); err != nil {
		t.Fatal(err)
	}
	stands := f.cf.Dump("z1")
	free := f.hold("dns-zone:cloudflare/z1")
	late := make(chan string, 1)
	go func() {
		code, out := f.call(sbxA, http.MethodDelete, "/project/pa/cloud/"+id, nil)
		late <- fmt.Sprint(code, " ", out)
	}()
	time.Sleep(500 * time.Millisecond) // it has looked up its row, and waits for the lock of the zone
	if _, err := f.db.C("cloudResource").DeleteByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	code, out = f.connect(sbxA, "pa", "example.org", cred)
	again := hostedData[cloud.CloudResource](t, code, out).ID
	free()
	if got := <-late; !strings.HasPrefix(got, "404 ") || again == id || f.row(again) == nil || f.cf.Dump("z1") != stands {
		t.Errorf("the late disconnect: %s; the new row %+v, the zone\n%s", got, f.row(again), f.cf.Dump("z1"))
	}
	if n, err := f.db.C("dns_name").Count(ctx, pgdoc.M{"projectId": "pa", "zone": "cloudflare/z1"}); err != nil || n != 1 {
		t.Errorf("%d names in the zone, %v", n, err)
	}
}

// A token that is deleted while a connect waits for its turn opens no zone.
func TestATokenDeletedWhileItConnects(t *testing.T) {
	f := newHostedFixture(t)
	cred := f.token(sbxA, "pa", "main", cfGood)
	free := f.hold("dns-zones:pa")
	done := make(chan string, 1)
	go func() { code, out := f.connect(sbxA, "pa", "example.org", cred); done <- fmt.Sprint(code, " ", out) }()
	f.waits("the connect waits")
	if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/dns-credentials/"+cred, nil); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	free()
	got := <-done
	if rows, err := f.rows.FindByProjectAndType(t.Context(), "pa", cloud.TypeDNSZone); err != nil || len(rows) != 0 || !strings.HasPrefix(got, "404 ") {
		t.Errorf("%s; %d zones, %v", got, len(rows), err)
	}
}

// A provider with config.region and no map of regions has a location for zones too.
func TestZonesAtCloudflareInOneRegion(t *testing.T) {
	f := newHostedFixture(t)
	for _, path := range []string{"resource-types", "service/CLOUD/location"} {
		if code, out := f.call(sbxA, http.MethodGet, "/project/pa/"+path, nil); code != http.StatusOK || !strings.Contains(out, `"dns-hosted"`) {
			t.Errorf("%s: %d %s", path, code, out)
		}
	}
}

// With the service switched off no more domains are connected. One that is connected keeps working and can be disconnected.
func TestZonesAtCloudflareSwitchedOff(t *testing.T) {
	f := newHostedFixture(t)
	cred := f.token(sbxA, "pa", "main", cfGood)
	code, out := f.connect(sbxA, "pa", "example.org", cred)
	path := "/project/pa/cloud/" + hostedData[cloud.CloudResource](t, code, out).ID
	if code, out := f.admin(http.MethodPut, "/admin/service/hosted", `{"config":{"services":{"dns":{"az1":false}}}}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := f.connect(sbxA, "pa", "example.net", cred); code != http.StatusNotFound {
		t.Errorf("connect: %d %s", code, out)
	}
	if code, out := f.call(sbxA, http.MethodPost, path+"/action", map[string]any{"action": "SET_RECORD", "data": map[string]any{"name": "new", "type": "A", "records": []string{"192.0.2.6"}}}); code != http.StatusOK {
		t.Errorf("edit: %d %s", code, out)
	}
	if code, out := f.call(sbxA, http.MethodDelete, path, nil); code >= 300 {
		t.Errorf("disconnect: %d %s", code, out)
	}
}

// nearlyFull is a project with 49 of its 50 zones, a proof for one more on PowerDNS and a token for one more at Cloudflare.
func nearlyFull(t *testing.T) (f *dnsFixture, proof string, connect func() int) {
	t.Helper()
	f = newDNSFixture(t)
	ctx := t.Context()
	cf := cftest.New(t)
	cf.Tokens[cfGood] = cftest.Token{Zones: []string{"z1"}}
	keys, err := textcrypt.NewBlobKeys("default-v1", map[string]string{"default-v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	creds := dnsnames.NewCredentials(f.db.C("dnsCredential"), keys)
	creds.Endpoint = cf.URL
	if err := errors.Join(creds.Store.Ensure(ctx), f.h.DNSNames().EnsureTable(ctx)); err != nil {
		t.Fatal(err)
	}
	f.h.SetDNSCredentials(creds)
	mustInsert(t, f.db, "externalService", hostedProvider("hosted"))
	if _, err := f.db.C("project").PushToArray(ctx, pgdoc.M{"_id": "p1"}, "services", pgdoc.M{"serviceId": "hosted", "provider": "dns-hosted", "region": "az1"}); err != nil {
		t.Fatal(err)
	}
	code, out := f.request(suspendedSub, http.MethodPost, "/project/p1/dns-credentials", map[string]string{"name": "main", "provider": "cloudflare", "token": cfGood})
	cred := hostedData[dnsCredView](t, code, out).ID
	d := f.challenge(t, "p1", "dns", "late.example.com")
	f.publish(d)
	f.verify(t, "p1", "dns", d)
	for i := range 49 {
		mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": fmt.Sprintf("z%d", i), "projectId": "p1", "serviceId": "gone", "externalId": fmt.Sprintf("z%d.example.net.", i), "type": cloud.TypeDNSZone})
	}
	return f, d["id"].(string), func() int {
		code, _ := f.request(suspendedSub, http.MethodPost, "/project/p1/cloud?serviceId=hosted", map[string]any{"type": "DNS_ZONE", "data": map[string]any{"name": "example.org", "credentialId": cred}})
		return code
	}
}

// Both kinds of create count under the same lock. While somebody holds it neither goes on, and then one of them gets the last place.
func TestBothKindsOfZonesAreCountedUnderOneLock(t *testing.T) {
	f, proof, connect := nearlyFull(t)
	free := holdLock(t, f.db, "dns-zones:p1")
	done := make(chan int, 2)
	go func() { done <- connect() }()
	go func() { code, _ := f.create("p1", "dns", "late.example.com", proof); done <- code }()
	lockWaits(t, f.db, "both wait", 2)
	free()
	codes := []int{<-done, <-done}
	slices.Sort(codes)
	n, err := f.db.C("cloudResource").Count(t.Context(), pgdoc.M{"projectId": "p1", "type": cloud.TypeDNSZone})
	if err != nil || n != 50 || !slices.Equal(codes, []int{http.StatusOK, http.StatusConflict}) {
		t.Errorf("%d zones, %v, answers %v", n, err, codes)
	}
}

// Start a quota check after the proof is consumed but before PowerDNS answers.
func createWhileCounting(t *testing.T, f *dnsFixture, id string, refuse bool) (func(), <-chan int) {
	t.Helper()
	reached, release := make(chan struct{}), make(chan struct{})
	original := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			close(reached)
			<-release
			if refuse {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
		}
		original.ServeHTTP(w, r)
	})
	done := make(chan int, 1)
	go func() { code, _ := f.create("p1", "dns", "late.example.com", id); done <- code }()
	defer close(release)
	select {
	case <-reached:
	case code := <-done:
		t.Fatalf("create returned %d before the PowerDNS request", code)
	}
	return holdLock(t, f.db, "dns-zones:p1"), done
}

// A quota check that read the rows before the insert must still see the open proof.
func TestACreatedZoneIsCountedWhileItGetsItsRow(t *testing.T) {
	f, id, _ := nearlyFull(t)
	free, done := createWhileCounting(t, f, id, false)
	lockWaits(t, f.db, "proof cleanup waits for the zones lock", 1)
	if n, err := f.db.C("cloudResource").Count(t.Context(), pgdoc.M{"projectId": "p1", "externalId": "late.example.com."}); err != nil || n != 1 {
		t.Errorf("expected the committed row while the lock was held: %d, %v", n, err)
	}
	if n, err := f.db.C("dns_ownership").Count(t.Context(), pgdoc.M{"_id": id, "unconfirmedAt": pgdoc.M{"$exists": true}}); err != nil || n != 1 {
		t.Errorf("the reservation ended while the lock was held: %d, %v", n, err)
	}
	free()
	if code := <-done; code != http.StatusOK {
		t.Errorf("create: %d", code)
	}
	if n, err := f.db.C("dns_ownership").Count(t.Context(), pgdoc.M{"_id": id, "unconfirmedAt": pgdoc.M{"$exists": true}}); err != nil || n != 0 {
		t.Errorf("the reservation stayed open: %d, %v", n, err)
	}
}

func TestARefusedCreateSettlesUnderTheZonesLock(t *testing.T) {
	f, id, _ := nearlyFull(t)
	free, done := createWhileCounting(t, f, id, true)
	lockWaits(t, f.db, "a refused create waits for the zones lock", 1)
	if n, err := f.db.C("dns_ownership").Count(t.Context(), pgdoc.M{"_id": id, "unconfirmedAt": pgdoc.M{"$exists": true}}); err != nil || n != 1 {
		t.Errorf("the reservation ended while the lock was held: %d, %v", n, err)
	}
	free()
	if code := <-done; code != http.StatusConflict {
		t.Errorf("create: %d, want 409", code)
	}
	if n, err := f.db.C("dns_ownership").Count(t.Context(), pgdoc.M{"_id": id, "unconfirmedAt": pgdoc.M{"$exists": true}}); err != nil || n != 0 {
		t.Errorf("the reservation stayed open: %d, %v", n, err)
	}
}

// Never release the lock to the create. Only proof cleanup may time out, not the row insert.
func TestACreatedZoneStaysWhenItsProofCannotBeSettled(t *testing.T) {
	f, id, connect := nearlyFull(t)
	free, done := createWhileCounting(t, f, id, false)
	code := <-done
	free()
	n, err := f.db.C("cloudResource").Count(t.Context(), pgdoc.M{"projectId": "p1", "externalId": "late.example.com."})
	if code != http.StatusOK || err != nil || n != 1 {
		t.Fatalf("create: %d; %d rows, %v", code, n, err)
	}
	if n, err := f.db.C("dns_ownership").Count(t.Context(), pgdoc.M{"_id": id, "unconfirmedAt": pgdoc.M{"$exists": true}}); err != nil || n != 1 {
		t.Fatalf("the open reservation: %d, %v", n, err)
	}
	if code := connect(); code != http.StatusConflict {
		t.Errorf("zone 51: %d", code)
	}
	if _, err := f.db.C("cloudResource").DeleteByID(t.Context(), "z0"); err != nil {
		t.Fatal(err)
	}
	if code := connect(); code != http.StatusOK {
		t.Errorf("zone 50 with both a row and an open proof for the same zone: %d", code)
	}
}

// The last place of the limit goes to one of two, a zone on PowerDNS or one at Cloudflare, whoever stores first.
func TestTheLastZoneGoesToOneOfTwo(t *testing.T) {
	for _, first := range []string{"Cloudflare", "PowerDNS"} {
		t.Run(first, func(t *testing.T) {
			f, id, connect := nearlyFull(t)
			ctx := t.Context()
			// While PowerDNS is asked for the last time before the create, or while it creates.
			during, connected := map[string]string{"Cloudflare": http.MethodGet, "PowerDNS": http.MethodPost}[first], 0
			original := f.server.Config.Handler
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == during && connected == 0 {
					connected = connect()
				}
				original.ServeHTTP(w, r)
			})
			code, out := f.create("p1", "dns", "late.example.com", id)
			n, err := f.db.C("cloudResource").Count(ctx, pgdoc.M{"projectId": "p1", "type": cloud.TypeDNSZone})
			if err != nil || n != 50 {
				t.Errorf("%d zones, %v", n, err)
			}
			var proof struct{ State string }
			if _, err := f.db.C("dns_ownership").Get(ctx, id, &proof); err != nil {
				t.Fatal(err)
			}
			if first == "Cloudflare" && (connected != http.StatusOK || code != http.StatusConflict || !strings.Contains(out, "50 is the most") || f.posts != 0 || proof.State != "VERIFIED") {
				t.Errorf("connected %d; PowerDNS %d %s, %d creates, proof %s", connected, code, out, f.posts, proof.State)
			}
			if first == "PowerDNS" && (connected != http.StatusConflict || code != http.StatusOK) {
				t.Errorf("connected %d; PowerDNS %d %s", connected, code, out)
			}
		})
	}
}
