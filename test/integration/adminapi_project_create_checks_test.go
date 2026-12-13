//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// projectCreateChecksDB is a database with organization org-1 paying with billing profile bp-1.
func projectCreateChecksDB(t *testing.T) *pgdoc.DB {
	t.Helper()
	db := freshPG(t)
	mustInsert(t, db, "organization", pgdoc.M{"_id": "org-1", "name": "Org", "billingProfileId": "bp-1"})
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp-1", "organizationId": "org-1", "sub": "member-sub"})
	return db
}

// projectCreateChecksList reads the projects back through GET /projects.
func projectCreateChecksList(t *testing.T, db *pgdoc.DB) []pgdoc.M {
	t.Helper()
	code, out := adminAPICall(t, db, http.MethodGet, "/projects", "")
	var env struct{ Data []pgdoc.M }
	if err := json.Unmarshal([]byte(out), &env); code != http.StatusOK || err != nil {
		t.Fatalf("GET /projects: %d %s", code, out)
	}
	return env.Data
}

// projects.md: a project needs a name and an organization that exists; a refused create stores nothing.
func TestAdminAPIProjectCreateNeedsItsOrganization(t *testing.T) {
	for _, c := range []struct {
		name, body string
		want       int
		message    string
	}{
		{"no name", `{"organization_id":"org-1"}`, http.StatusBadRequest, "name is required"},
		{"empty name", `{"name":"","organization_id":"org-1"}`, http.StatusBadRequest, "name is required"},
		{"name of spaces", `{"name":"   ","organization_id":"org-1"}`, http.StatusBadRequest, "name is required"},
		{"no organization_id", `{"name":"p"}`, http.StatusBadRequest, "organization_id is required"},
		{"unknown organization_id", `{"name":"p","organization_id":"000000000000000000000000"}`, http.StatusNotFound, "Organization not found"},
		// The order of the refusals: name, organization_id, provisioning not wired, organization, billing profile.
		{"nothing", `{}`, http.StatusBadRequest, "name is required"},
		{"no name, unknown organization", `{"organization_id":"000000000000000000000000"}`, http.StatusBadRequest, "name is required"},
		{"no organization_id, provision", `{"name":"p","provision":[{}]}`, http.StatusBadRequest, "organization_id is required"},
		{"unknown organization, provision", `{"name":"p","organization_id":"000000000000000000000000","provision":[{}]}`,
			http.StatusNotImplemented, "project provisioning not implemented"},
		{"unknown organization and billing profile", `{"name":"p","organization_id":"000000000000000000000000","billing_profile_id":"bp-x"}`,
			http.StatusNotFound, "Organization not found"},
		{"unknown billing profile", `{"name":"p","organization_id":"org-1","billing_profile_id":"bp-x"}`, http.StatusNotFound, "Billing profile not found"},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := projectCreateChecksDB(t)
			code, out := adminAPICall(t, db, http.MethodPost, "/projects", c.body)
			var env struct{ Error struct{ Message string } }
			_ = json.Unmarshal([]byte(out), &env)
			if code != c.want || env.Error.Message != c.message {
				t.Errorf("POST /projects %s: %d %s, want %d %q", c.body, code, out, c.want, c.message)
			}
			if got := projectCreateChecksList(t, db); len(got) != 0 {
				t.Errorf("%d project(s) listed after the refusal, want 0: %v", len(got), got)
			}
		})
	}
}

// A valid create answers as before: DISABLED, no members, the organization's billing profile as the effective one when
// the body leaves billing_profile_id out, and the project's own when it names one. The name is stored trimmed.
func TestAdminAPIProjectCreateWithItsOrganization(t *testing.T) {
	db := projectCreateChecksDB(t)
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp-2", "sub": "member-sub"})
	for _, c := range []struct{ body, wantName, wantBP string }{
		{`{"name":"p","organization_id":"org-1"}`, "p", "bp-1"},
		{`{"name":"q","organization_id":"org-1","billing_profile_id":"bp-2"}`, "q", "bp-2"},
		{`{"name":"  x  ","organization_id":"org-1"}`, "x", "bp-1"},
	} {
		code, out := adminAPICall(t, db, http.MethodPost, "/projects", c.body)
		var env struct{ Data pgdoc.M }
		_ = json.Unmarshal([]byte(out), &env)
		d := env.Data
		members, _ := d["members"].([]any)
		if code != http.StatusOK || d["name"] != c.wantName || d["status"] != "DISABLED" || d["organization_id"] != "org-1" ||
			d["billing_profile_id"] != c.wantBP || members == nil || len(members) != 0 {
			t.Errorf("POST /projects %s: %d %s, want 200 %q DISABLED of org-1, billing profile %s, no members",
				c.body, code, out, c.wantName, c.wantBP)
		}
	}
	names := map[any]bool{}
	for _, p := range projectCreateChecksList(t, db) {
		names[p["name"]] = true
	}
	if len(names) != 3 || !names["p"] || !names["q"] || !names["x"] {
		t.Errorf("projects listed by name %v, want p, q and x", names)
	}
}

// With a platform cloud wired, a refused create with provision reaches neither the store nor the cloud.
func TestAdminAPIProjectCreateRefusedNeverProvisions(t *testing.T) {
	for _, c := range []struct {
		name, body string
		want       int
	}{
		{"no name", `{"organization_id":"org-1","provision":[{}]}`, http.StatusBadRequest},
		{"no organization_id", `{"name":"p","provision":[{}]}`, http.StatusBadRequest},
		{"unknown organization", `{"name":"p","organization_id":"000000000000000000000000","provision":[{}]}`, http.StatusNotFound},
		{"unknown billing profile", `{"name":"p","organization_id":"org-1","billing_profile_id":"bp-x","provision":[{}]}`, http.StatusNotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := projectCreateChecksDB(t)
			calls := 0
			h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), nil,
				audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
			h.SetBootstrapProject(func(context.Context, string) error { calls++; return nil })
			r := chi.NewRouter()
			h.Routes(r)
			req := httptest.NewRequest(http.MethodPost, "/projects", strings.NewReader(c.body))
			req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"}))
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != c.want || calls != 0 {
				t.Errorf("POST /projects %s: %d %s, %d cloud call(s); want %d and 0", c.body, w.Code, w.Body, calls, c.want)
			}
			if got := projectCreateChecksList(t, db); len(got) != 0 {
				t.Errorf("%d project(s) listed after the refusal, want 0", len(got))
			}
		})
	}
}
