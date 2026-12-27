//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type certIssueView struct {
	ID, Name, Source, Status, Reason string
	Names                            []string
	Generation                       int
	ACME                             *struct {
		Names              []string
		Authority, KeyType string
	}
	Items []dnsnames.Item
}

// The routes of the certificates that the portal gets: what a form asks before it orders, the order, other names, and a renewal
// now. Reading needs read and the rest manage, never the right for DNS tokens. A token that a certificate needs stays. Where the
// site names no authority nothing of it is offered and nothing is taken. No authority is asked for anything here: nobody runs the
// orders.
func TestCertificateIssueRoutes(t *testing.T) {
	f := newDNSCredFixture(t)
	keys, err := textcrypt.NewBlobKeys("default-v1", map[string]string{"default-v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetLBCertificates(f.db.C("lb_certificates"), keys)
	jobs := durablejobs.New(f.db)
	if err := jobs.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	engine := &acme.Engine{DB: f.db, Jobs: jobs, Keys: keys, Site: func(context.Context) (acme.Site, error) { return acme.Site{}, nil }}
	if err := engine.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.h.SetCertificateOrders(engine)
	const base = "/project/pa/certificates"
	call := func(sub, method, path, body string, into any) (int, string) {
		t.Helper()
		code, out := f.do(sub, method, path, body)
		var env struct{ Data json.RawMessage }
		if json.Unmarshal([]byte(out), &env) == nil && into != nil && code == http.StatusOK {
			if err := json.Unmarshal(env.Data, into); err != nil {
				t.Fatalf("%s %s: %s", method, path, out)
			}
		}
		return code, out
	}
	const ask = `{"name":"shop","acme":{"names":["*.shop.example.org","shop.example.org"]}}`

	// No authority: as before.
	if _, out := call(sbxA, http.MethodGet, "/project/pa/certificate-options", "", nil); strings.Contains(out, "authorities") || strings.Contains(out, "clusterAnnotation") {
		t.Errorf("options without an authority: %s", out)
	}
	for path, body := range map[string]string{base: ask, base + "/check": `{"names":["shop.example.org"]}`} {
		if code, out := call(sbxA, http.MethodPost, path, body, nil); code != http.StatusConflict || !strings.Contains(out, "does not get certificates by itself") {
			t.Errorf("%s without an authority: %d %s", path, code, out)
		}
	}

	engine.Authorities = []acme.Authority{acme.LetsEncrypt, {ID: "test", Name: "Test authority", Directory: "https://ca.invalid/dir"}}
	f.h.SetLBGateway(lbgw.NewStore(f.db))
	for _, cred := range []lbgw.Credential{
		{ID: "old", ProjectID: "pa", Protocol: 1},
		{ID: "other", ProjectID: "pb", Protocol: 1},
		{ID: "current", ProjectID: "pa", Protocol: 2},
	} {
		if err := f.db.C("lbGatewayCredential").Upsert(t.Context(), cred.ID, cred); err != nil {
			t.Fatal(err)
		}
	}
	var options struct {
		Authorities       []dnsnames.Authority
		ClusterAnnotation string
		ClustersToUpdate  []string
	}
	call(sbxA, http.MethodGet, "/project/pa/certificate-options", "", &options)
	if options.ClusterAnnotation != "proxcloud.io/lb-certificate" || !slices.Equal(options.ClustersToUpdate, []string{"old"}) ||
		!slices.Equal(options.Authorities, []dnsnames.Authority{{ID: "letsencrypt", Name: "Let's Encrypt", Public: true}, {ID: "test", Name: "Test authority"}}) {
		t.Errorf("options: %+v", options)
	}
	var items []dnsnames.Item
	if code, out := call(sbxA, http.MethodPost, base+"/check", `{"names":["*.shop.example.org","shop.example.org","example.com"]}`, &items); code != http.StatusOK || len(items) != 2 ||
		items[0].Kind != "dns-credential" || items[0].State != dnsnames.Waiting || !items[0].Required || items[0].ID != "_acme-challenge.shop.example.org" || items[0].Values == nil {
		t.Fatalf("check without a token: %d %s", code, out)
	}
	if n, err := f.db.C("certificateOrder").Count(t.Context(), pgdoc.M{}); err != nil || n != 0 {
		t.Errorf("a check ordered: %d %v", n, err)
	}
	for body, want := range map[string]string{
		`{"names":["com"]}`: "Enter domain names",
		`{"names":[]}`:      "1 to 20 names",
		`{"names":["a.example.org"],"authority":"nobody"}`: "Unknown certificate authority",
		`{"names":["a.example.org"],"keyType":"dsa"}`:      "Keys are",
		`{"names":["a.example.org","*.example.org"]}`:      "covers a.example.org already",
		`["a.example.org"]`:                                "names as a JSON list",
	} {
		if code, out := call(sbxA, http.MethodPost, base+"/check", body, nil); code != http.StatusBadRequest || !strings.Contains(out, want) {
			t.Errorf("check %s: %d %s", body, code, out)
		}
	}

	var made certIssueView
	if code, out := call(sbxA, http.MethodPost, base, ask, &made); code != http.StatusOK || made.Status != "ISSUING" || made.Generation != 0 || made.Source != "acme" || made.ACME == nil ||
		made.ACME.Authority != "letsencrypt" || made.ACME.KeyType != acme.KeyECDSA || !slices.Equal(made.Names, []string{"*.shop.example.org", "shop.example.org"}) {
		t.Fatalf("ordered: %d %s", code, out)
	}
	if n, err := f.db.C("certificateOrder").Count(t.Context(), pgdoc.M{"certificateId": made.ID, "result": pgdoc.M{"$exists": false}}); err != nil || n != 1 {
		t.Errorf("%d open orders, %v", n, err)
	}
	for body, want := range map[string]string{
		ask: "already has a certificate named shop",
		`{"name":"x","acme":{"names":["shop.example.org","*.shop.example.org"]}}`:                          "for exactly these names already",
		`{"name":"My Shop","acme":{"names":["other.example.org"]}}`:                                        "lowercase letters",
		`{"name":"x","acme":{"names":["other.example.org"]},"certificate":"PEM words","privateKey":"key"}`: "either acme",
	} {
		if code, out := call(sbxA, http.MethodPost, base, body, nil); code < 400 || !strings.Contains(out, want) || strings.Contains(out, "PEM words") {
			t.Errorf("order %s: %d %s", body, code, out)
		}
	}

	// Without a name it gets one from its domain, and the other authority's certificate for the same names is another matter.
	var test certIssueView
	if code, out := call(sbxA, http.MethodPost, base, `{"acme":{"names":["shop.example.org","*.shop.example.org"],"authority":"test","keyType":"rsa-2048"}}`, &test); code != http.StatusOK || !strings.HasPrefix(test.Name, "shop-example-org-") {
		t.Fatalf("of the test authority: %d %s", code, out)
	}
	// Other names, under the same id.
	if code, out := call(sbxA, http.MethodPut, base+"/"+test.ID, `{"acme":{"names":["other.example.org"],"authority":"test"}}`, &test); code != http.StatusOK || !slices.Equal(test.Names, []string{"other.example.org"}) {
		t.Fatalf("other names: %d %s", code, out)
	}
	if n, err := f.db.C("certificateOrder").Count(t.Context(), pgdoc.M{"certificateId": test.ID, "result": pgdoc.M{"$exists": false}}); err != nil || n != 1 {
		t.Errorf("%d open orders for other names, %v", n, err)
	}
	// What a change leaves out stays, but for an authority that is offered no more.
	asks := func(names, authority string) {
		t.Helper()
		if code, out := call(sbxA, http.MethodPut, base+"/"+test.ID, `{"acme":{"names":["`+names+`"]}}`, &test); code != http.StatusOK || !slices.Equal(test.ACME.Names, []string{names}) ||
			test.ACME.Authority != authority || test.ACME.KeyType != acme.KeyRSA {
			t.Errorf("names alone: %d %s, want them of %s with the RSA key", code, out, authority)
		}
	}
	asks("third.example.org", "test")
	offered := engine.Authorities
	engine.Authorities = offered[:1]
	asks("other.example.org", "letsencrypt")
	engine.Authorities = offered

	// A renewal, and no promise of a revocation where there is nothing to revoke; not the other tenant's.
	for _, c := range []struct {
		sub, path, body string
		code            int
	}{
		{sbxA, base + "/" + made.ID + "/renew", `{"revokeOld":true}`, http.StatusConflict},
		{sbxA, base + "/" + made.ID + "/renew", `{"revokeNow":true}`, http.StatusConflict},
		{sbxA, base + "/" + made.ID + "/renew", `{"revokeNow":true,"generation":1}`, http.StatusBadRequest},
		{sbxB, "/project/pb/certificates/" + made.ID + "/renew", `{"revokeOld":true}`, http.StatusNotFound},
		{sbxB, "/project/pb/certificates/" + made.ID + "/renew", `{}`, http.StatusNotFound},
		{sbxB, base + "/" + made.ID + "/renew", `{}`, http.StatusNotFound},
		{sbxA, base + "/" + made.ID + "/renew", `{}`, http.StatusOK},
	} {
		if code, out := call(c.sub, http.MethodPost, c.path, c.body, nil); code != c.code {
			t.Errorf("renew %s by %s: %d %s", c.body, c.sub, code, out)
		}
	}

	// The token its renewals need.
	token := f.add(sbxA, "pa", "main", cfNext)
	if code, out := call(sbxA, http.MethodDelete, "/project/pa/dns-credentials/"+token.ID, "", nil); code != http.StatusConflict || !strings.Contains(out, "is renewed with this token") {
		t.Errorf("a token in use was deleted: %d %s", code, out)
	}
	second := f.add(sbxA, "pa", "second", cfNext)
	if code, out := call(sbxA, http.MethodDelete, "/project/pa/dns-credentials/"+token.ID, "", nil); code != http.StatusOK {
		t.Errorf("a token that another stands in for: %d %s", code, out)
	}
	items = nil
	call(sbxA, http.MethodPost, base+"/check", `{"names":["shop.example.org"]}`, &items)
	if len(items) != 1 || items[0].Required || items[0].State != dnsnames.Waiting {
		t.Errorf("a token that proved nothing yet: %+v", items)
	}
	if code, out, _ := f.call(sbxA, http.MethodPost, "/project/pa/dns-credentials/"+second.ID+"/check", map[string]string{"name": "shop.example.org"}); code != http.StatusOK {
		t.Fatalf("check: %d %s", code, out)
	}
	items = nil
	call(sbxA, http.MethodPost, base+"/check", `{"names":["shop.example.org"]}`, &items)
	if len(items) != 1 || items[0].State != dnsnames.Ready || !strings.Contains(items[0].Message, "second") {
		t.Errorf("a token that proved it: %+v", items)
	}

	// Roles: manage alone orders and renews; read alone does neither; a suspended project neither.
	writes := map[string]string{base: `{"acme":{"names":["r%.example.org"]}}`, base + "/check": `{"names":["r.example.org"]}`, base + "/" + made.ID + "/renew": `{}`}
	for _, c := range []struct {
		what   string
		grants []string
		code   int
	}{
		{"manage", []string{rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceManage}, http.StatusOK},
		{"read", []string{rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceAPIAcc}, http.StatusForbidden},
	} {
		f.role(c.what, c.grants)
		for path, body := range writes {
			if code, out := call(c.what, http.MethodPost, path, strings.Replace(body, "%", c.what, 1), nil); code != c.code {
				t.Errorf("%s with %s: %d %s", path, c.what, code, out)
			}
		}
		if code, out := call(c.what, http.MethodGet, base, "", nil); code != http.StatusOK {
			t.Errorf("list with %s: %d %s", c.what, code, out)
		}
	}
	if _, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path string }{{http.MethodPost, base}, {http.MethodPut, base + "/" + test.ID}, {http.MethodPost, base + "/" + made.ID + "/renew"}} {
		if code, out := call(sbxA, c.method, c.path, `{"name":"late","acme":{"names":["late.example.org"]}}`, nil); code != http.StatusConflict {
			t.Errorf("%s %s in a suspended project: %d %s", c.method, c.path, code, out)
		}
	}
}

// role makes a member of project pa, by the name of the role, who has these permissions alone.
func (f *dnsCredFixture) role(name string, grants []string) {
	f.t.Helper()
	for table, doc := range map[string]pgdoc.M{
		"users":                {"sub": name, "email": name + "@example.org"},
		"roleDefinition":       {"_id": pgdoc.NewID(), "organizationId": "oa", "name": "only-" + name, "permissions": grants},
		"organization_members": {"_id": "om-" + name, "organizationId": "oa", "sub": name, "roles": []string{"only-" + name}},
	} {
		if _, err := f.db.C(table).InsertOne(f.t.Context(), doc); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := f.db.C("project").PushToArray(f.t.Context(), pgdoc.M{"_id": "pa"}, "memberships", pgdoc.M{"sub": name, "role": project.RoleMember}); err != nil {
		f.t.Fatal(err)
	}
}
