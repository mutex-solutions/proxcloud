//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// badNames are bodies with a name that no project and no organization can have.
var badNames = []string{`{"name":""}`, `{"name":"   "}`, `{"name":"a\u0000b"}`, `{"name":"a\nb"}`, `{"name":"` + strings.Repeat("x", 256) + `"}`}

// brokenBodies cannot be read as an object with a name.
var brokenBodies = []string{``, `{"name":`, `[]`, `{"name":123}`}

// docCount is how many documents a table holds.
func docCount(t *testing.T, db *pgdoc.DB, table string) int64 {
	t.Helper()
	n, err := db.C(table).Count(context.Background(), pgdoc.M{})
	if err != nil {
		t.Fatal(err)
	}
	return int64(n)
}

// TestBadNamesAndBodiesChangeNothing: the customer's routes that write a name refuse a body they cannot read and a name
// that is empty or cannot be stored, and leave what is there.
func TestBadNamesAndBodiesChangeNothing(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("acme", map[string]string{"owner": "OWNER", "mia": "MEMBER"})
	p, err := f.projSvc.CreateProject(context.Background(), "owner", " shop ", orgID, []string{"mia"})
	if err != nil || p.Name != "shop" {
		t.Fatalf("create: %+v %v, want the name without the spaces around it", p, err)
	}
	rename, organization := "/project/"+p.ID+"/rename", "/organizations/"+orgID
	orgName := func() string {
		o, err := f.orgs.FindByID(context.Background(), orgID)
		if err != nil || o == nil {
			t.Fatal(o, err)
		}
		return o.Name + "/" + o.Description
	}
	for _, body := range append(append([]string{`{}`}, badNames...), brokenBodies...) {
		f.want("owner", http.MethodPost, rename, body, 400)
		if got := f.project(p.ID).Name; got != "shop" {
			t.Fatalf("rename %s left the name %q", body, got)
		}
		f.want("owner", http.MethodPost, "/organizations", body, 400)
		inOrg := strings.Replace(body, `{`, `{"organizationId":"`+orgID+`",`, 1)
		if body == `{}` {
			inOrg = `{"organizationId":"` + orgID + `"}`
		}
		f.want("owner", http.MethodPost, "/project", inOrg, 400)
		status := 400
		if body == `{}` || body == `{"name":""}` || body == `` { // these ask for no change
			status = 200
		}
		f.want("owner", http.MethodPut, organization, body, status)
		if got := orgName(); got != "acme/" {
			t.Fatalf("update %s left the organization %q", body, got)
		}
	}
	if n, m := docCount(t, f.db, "project"), docCount(t, f.db, "organization"); n != 1 || m != 1 {
		t.Fatalf("the refused creates left %d projects and %d organizations, want 1 and 1", n, m)
	}
	f.want("owner", http.MethodPut, organization, `{"name":"","description":"d"}`, 200)
	if got := orgName(); got != "acme/d" {
		t.Errorf("an update with an empty name left %q", got)
	}
	f.want("owner", http.MethodPost, rename, `{"name":"  new  "}`, 200)
	if got := f.project(p.ID).Name; got != "new" {
		t.Errorf("rename stored %q, want the name without the spaces around it", got)
	}

	// The other writes of these handlers: a value of the wrong type is not an empty one.
	invite := "/project-invites/invite"
	f.want("owner", http.MethodPost, invite, `{"email":["x@example.invalid"],"projectId":"`+p.ID+`"}`, 400)
	f.want("owner", http.MethodPost, invite, `{"projectId":"`+p.ID+`"}`, 400)
	f.want("owner", http.MethodPut, "/project/"+p.ID+"/members/mia/role", `{"role":["OWNER"]}`, 400)
	f.want("owner", http.MethodPost, organization+"/roles", `{"name":"OPS","description":"a\u0000b","permissions":["project:read"]}`, 400)
	f.want("owner", http.MethodPost, organization+"/roles", `{"name":"OPS","description":1,"permissions":["project:read"]}`, 400)
	if n := docCount(t, f.db, "projectInvite"); n != 0 {
		t.Errorf("a refused invitation left %d rows", n)
	}

	// An id in the URL that no document can have, in a read by id and in one by filter.
	for _, path := range []string{"/project/" + p.ID + "%00", "/project/" + p.ID + "%FF", organization + "%00"} {
		if code, body := f.do("owner", http.MethodGet, path, ""); code != 404 && code != 400 {
			t.Errorf("GET %s: %d %s, want 404 or 400", path, code, body)
		}
	}
	f.want("owner", http.MethodGet, "/project/"+p.ID+"%00", "", 404)
	f.want("owner", http.MethodGet, "/project-invites/abc%00", "", 400)
}

// TestAccountRefusesBadRequests: a personal token is never made with a wider scope or a later end than the body tried to
// ask for, and a name that cannot be stored is refused.
func TestAccountRefusesBadRequests(t *testing.T) {
	f := newAuthzFixture(t)
	f.person("owner")
	pat := f.db.C("client_api_keys")
	r := chi.NewRouter()
	account.NewHandler(user.NewRepo(f.db), audit.NewService(audit.NewRepo(f.db), slog.New(slog.DiscardHandler)), pat).Routes(r)
	f.router = r
	for _, body := range []string{
		`{"description":"k1","scope":"read","expiresInDays":"1"}`,
		`{"description":"k2","scope":["read"],"expiresInDays":1}`,
		`{"description":123,"scope":"read","expiresInDays":1}`,
		`{"description":"a\u0000b","scope":"read"}`,
		`{"scope":"read"`,
	} {
		f.want("owner", http.MethodPost, "/user/api-keys", body, 400)
	}
	if n := docCount(t, f.db, "client_api_keys"); n != 0 {
		t.Fatalf("the refused requests made %d tokens", n)
	}
	f.want("owner", http.MethodPost, "/user/api-keys", `{"description":"k","scope":"read","expiresInDays":1}`, 200)
	f.want("owner", http.MethodPost, "/user/api-keys", ``, 200) // every field may be left out
	// 50 valid tokens, with or without an end, are the most; an expired one does not count.
	mustInsert(t, f.db, "client_api_keys", pgdoc.M{"_id": "expired", "sub": "owner", "expiresAt": time.Now().UTC().Add(-time.Hour)})
	for range 48 {
		f.want("owner", http.MethodPost, "/user/api-keys", ``, 200)
	}
	f.want("owner", http.MethodPost, "/user/api-keys", ``, 409)

	f.want("owner", http.MethodPost, "/account/name", `{"firstName":"Ada","lastName":"L"}`, 200)
	for _, body := range []string{`{"firstName":"a\u0000b","lastName":"x"}`, `{"firstName":1}`, `[]`} {
		f.want("owner", http.MethodPost, "/account/name", body, 400)
	}
	f.want("owner", http.MethodPost, "/account/name", `{"firstName":"  ","lastName":" M "}`, 200)
	u, err := user.NewRepo(f.db).FindBySub(context.Background(), "owner")
	if err != nil || u.FirstName != "Ada" || u.LastName != "M" {
		t.Errorf("the account holds %q %q (%v), want Ada M", u.FirstName, u.LastName, err)
	}
	f.want("owner", http.MethodPost, "/user/custom-info/k?value=%00", "", 400)
}

// TestOperatorNamesAreChecked: the operator's console and the Admin API hold the same rule for a name.
func TestOperatorNamesAreChecked(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "organization", pgdoc.M{"_id": "o1", "name": "acme"})
	mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "name": "shop", "organizationId": "o1", "status": "ENABLED"})
	const iss, cid = "test-iss", "test-cid"
	router := chi.NewRouter()
	admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, "", iss, cid).Routes(router)
	console := func(method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid})))
		return w.Code, w.Body.String()
	}
	adminAPI := func(method, path, body string) (int, string) { return adminAPICall(t, db, method, path, body) }
	inOrg := func(body, field string) string {
		return strings.NewReplacer(`{"name"`, `{"`+field+`":"o1","name"`).Replace(body)
	}
	names := func() (org, project string) {
		var o, p struct {
			Name string `json:"name"`
		}
		for table, v := range map[string]any{"organization": &o, "project": &p} {
			if _, err := db.C(table).Get(t.Context(), map[string]string{"organization": "o1", "project": "p1"}[table], v); err != nil {
				t.Fatal(err)
			}
		}
		return o.Name, p.Name
	}
	for _, body := range badNames {
		for _, c := range []struct {
			what         string
			do           func(method, path, body string) (int, string)
			method, path string
			body         string
		}{
			{"console", console, http.MethodPost, "/admin/organizations", body},
			{"console", console, http.MethodPut, "/admin/organizations/o1", body},
			{"console", console, http.MethodPost, "/admin/project", strings.Replace(inOrg(body, "organizationId"), `"name"`, `"projectName"`, 1)},
			{"console", console, http.MethodPut, "/admin/project/p1", inOrg(body, "organizationId")},
			{"Admin API", adminAPI, http.MethodPost, "/organizations", body},
			{"Admin API", adminAPI, http.MethodPut, "/organizations/o1", body},
			{"Admin API", adminAPI, http.MethodPost, "/projects", inOrg(body, "organization_id")},
		} {
			if code, out := c.do(c.method, c.path, c.body); code != http.StatusBadRequest {
				t.Errorf("%s %s %s %.60s: %d %s, want 400", c.what, c.method, c.path, c.body, code, out)
			}
		}
		if o, p := names(); o != "acme" || p != "shop" {
			t.Fatalf("%.60s left %q and %q", body, o, p)
		}
	}
	if n, m := docCount(t, db, "organization"), docCount(t, db, "project"); n != 1 || m != 1 {
		t.Fatalf("the refused creates left %d organizations and %d projects", n, m)
	}
	if code, out := console(http.MethodPut, "/admin/organizations/o1", `{"name":" new "}`); code != http.StatusOK {
		t.Errorf("rename: %d %s", code, out)
	}
	if o, _ := names(); o != "new" {
		t.Errorf("the organization is called %q, want the name without the spaces around it", o)
	}
}

// TestS3KeyNameIsOneKey: a second create of a name, later or at the same time, never reaches the object store, so the
// secret in use stays; a create that failed there leaves the name free.
func TestS3KeyNameIsOneKey(t *testing.T) {
	keys := cephcred.NewKeyRepo(freshPG(t), textcrypt.New("test-key"))
	ctx := t.Context()
	key := func() *cephcred.S3Key {
		return &cephcred.S3Key{ProjectID: "p1", ServiceID: "s3", Name: "writer", RGWUID: "pc-p1-writer"}
	}
	var issued atomic.Int32
	down := errors.New("the store does not answer")
	if err := keys.Create(ctx, key(), func(context.Context) (string, string, error) { return "", "", down }); !errors.Is(err, down) {
		t.Fatalf("a failed create: %v", err)
	}
	first := key()
	err := keys.Create(ctx, first, func(ctx context.Context) (string, string, error) {
		// Another request for the same name while the store works on this one.
		if err := keys.Create(ctx, key(), func(context.Context) (string, string, error) {
			issued.Add(1)
			return "a", "second", nil
		}); !errors.Is(err, cephcred.ErrKeyBusy) { // there is no key yet, and the first create can still fail
			t.Errorf("a create at the same time: %v, want ErrKeyBusy", err)
		}
		issued.Add(1)
		return "a", "first", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Create(ctx, key(), func(context.Context) (string, string, error) {
		issued.Add(1)
		return "a", "third", nil
	}); !errors.Is(err, cephcred.ErrKeyExists) {
		t.Errorf("a second create: %v, want ErrKeyExists", err)
	}
	stored, err := keys.GetOwned(ctx, first.ID, "p1", "s3")
	if err != nil || stored == nil || stored.SecretKey != "first" || issued.Load() != 1 {
		b, _ := json.Marshal(stored)
		t.Errorf("stored %s (%v) after %d issues, want the first secret and 1 issue", b, err, issued.Load())
	}
}
