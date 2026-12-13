//go:build integration

package integration

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The operator console's user delete removes the user from every organization and project; it refuses the only owner
// of an organization, naming it, before anything is removed; and its database writes are one transaction, so a delete
// that stops after the login keeps the rest and is finished by sending it again.
func TestAdminConsoleUserDeleteLeavesNoMembership(t *testing.T) {
	ctx := context.Background()
	const iss, cid = "test-iss", "test-cid"
	type fixture struct {
		h     *admin.Handler
		r     chi.Router
		db    *pgdoc.DB
		orgs  *org.Repo
		orgID string
	}
	setup := func(t *testing.T) *fixture {
		db := freshPG(t)
		f := &fixture{db: db, orgs: org.NewRepo(db), r: chi.NewRouter()}
		f.h = admin.NewHandler(admin.NewRepo(db), nil, user.NewRepo(db), nil, nil, nil, nil, nil,
			audit.NewService(audit.NewRepo(db), slog.Default()), nil, "", iss, cid)
		f.h.Routes(f.r)
		for _, sub := range []string{"owner-sub", "gone-sub"} {
			if _, err := db.C("users").InsertOne(ctx, pgdoc.M{"_id": sub + "-id", "sub": sub, "email": sub + "@example.com"}); err != nil {
				t.Fatal(err)
			}
		}
		o, err := f.orgs.Insert(ctx, &org.Organization{Name: "o"})
		if err != nil {
			t.Fatal(err)
		}
		f.orgID = o.ID
		if _, err := f.orgs.AddMember(ctx, o.ID, "owner-sub", "OWNER"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.orgs.AddMember(ctx, o.ID, "gone-sub", "MEMBER"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.C("project").InsertOne(ctx, pgdoc.M{"_id": "proj-1", "name": "p", "organizationId": o.ID,
			"memberships": pgdoc.A{pgdoc.M{"sub": "gone-sub", "role": "MEMBER"}}}); err != nil {
			t.Fatal(err)
		}
		return f
	}
	do := func(f *fixture, method, path string) (int, string) {
		req := httptest.NewRequest(method, path, nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid}))
		w := httptest.NewRecorder()
		f.r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	projectsOf := func(f *fixture, sub string) int64 {
		n, err := f.db.C("project").Count(ctx, pgdoc.M{"memberships": pgdoc.M{"$contains": pgdoc.M{"sub": sub}}})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	untouched := func(t *testing.T, f *fixture) {
		t.Helper()
		if code, b := do(f, http.MethodGet, "/admin/user/gone-sub-id"); code != http.StatusOK {
			t.Errorf("user after a refused delete: %d %s", code, b)
		}
		if code, b := do(f, http.MethodGet, "/admin/organizations/"+f.orgID+"/members"); code != http.StatusOK || !strings.Contains(b, "gone-sub") {
			t.Errorf("members after a refused delete: %d %s, want gone-sub still there", code, b)
		}
		if n := projectsOf(f, "gone-sub"); n != 1 {
			t.Errorf("projects after a refused delete: %d, want 1", n)
		}
	}

	t.Run("member", func(t *testing.T) {
		f := setup(t)
		if code, b := do(f, http.MethodDelete, "/admin/user/gone-sub-id"); code != http.StatusOK {
			t.Fatalf("delete: %d %s", code, b)
		}
		if code, b := do(f, http.MethodGet, "/admin/organizations/"+f.orgID+"/members"); code != http.StatusOK ||
			strings.Contains(b, "gone-sub") || !strings.Contains(b, "owner-sub") {
			t.Errorf("members after the delete: %d %s, want only the owner", code, b)
		}
		if n := projectsOf(f, "gone-sub"); n != 0 {
			t.Errorf("projects of the deleted user: %d, want 0", n)
		}
	})

	t.Run("last owner", func(t *testing.T) {
		f := setup(t)
		var logins atomic.Int32
		f.h.SetKeycloak(keycloakStandIn(t, func(int) int { logins.Add(1); return http.StatusNoContent }))
		theirs, err := f.orgs.Insert(ctx, &org.Organization{Name: "theirs"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.orgs.AddMember(ctx, theirs.ID, "gone-sub", "OWNER"); err != nil {
			t.Fatal(err)
		}
		code, b := do(f, http.MethodDelete, "/admin/user/gone-sub-id")
		if code != http.StatusBadRequest ||
			!strings.Contains(b, `"message":"An organization must keep at least one owner: this user is the only owner of \"theirs\""`) {
			t.Errorf("delete of the last owner: %d %s, want 400 naming the organization", code, b)
		}
		untouched(t, f)
		if n := logins.Load(); n != 0 {
			t.Errorf("logins removed by a refused delete: %d", n)
		}
	})

	t.Run("last owner since the provider was asked", func(t *testing.T) {
		f := setup(t)
		shared, err := f.orgs.Insert(ctx, &org.Organization{Name: "shared"})
		if err != nil {
			t.Fatal(err)
		}
		for _, sub := range []string{"owner-sub", "gone-sub"} {
			if _, err := f.orgs.AddMember(ctx, shared.ID, sub, "OWNER"); err != nil {
				t.Fatal(err)
			}
		}
		var removed atomic.Int32
		f.h.SetKeycloak(keycloakStandIn(t, func(n int) int {
			if n > 1 {
				return http.StatusNotFound
			}
			if err := f.orgs.UpdateMemberRole(ctx, shared.ID, "owner-sub", "MEMBER"); err != nil {
				t.Error(err)
			}
			removed.Add(1)
			return http.StatusNoContent
		}))
		code, b := do(f, http.MethodDelete, "/admin/user/gone-sub-id")
		if code != http.StatusBadRequest ||
			!strings.Contains(b, `"message":"An organization must keep at least one owner: this user is the only owner of \"shared\""`) {
			t.Errorf("delete of a user who became the last owner: %d %s, want 400 naming the organization", code, b)
		}
		if n := removed.Load(); n != 1 {
			t.Errorf("logins removed: %d, want 1", n)
		}
		untouched(t, f)
		if err := f.orgs.UpdateMemberRole(ctx, shared.ID, "owner-sub", "OWNER"); err != nil {
			t.Fatal(err)
		}
		if code, b := do(f, http.MethodDelete, "/admin/user/gone-sub-id"); code != http.StatusOK {
			t.Errorf("delete again: %d %s, want 200", code, b)
		}
		if code, b := do(f, http.MethodGet, "/admin/user/gone-sub-id"); code != http.StatusNotFound {
			t.Errorf("user after the delete: %d %s, want 404", code, b)
		}
		if n := projectsOf(f, "gone-sub"); n != 0 {
			t.Errorf("projects after the delete: %d, want 0", n)
		}
	})

	t.Run("no transaction while the provider is asked", func(t *testing.T) {
		f := setup(t)
		var open atomic.Int32
		f.h.SetKeycloak(keycloakStandIn(t, func(int) int {
			open.Store(int32(openTransactions(t, f.db)))
			return http.StatusNoContent
		}))
		if code, b := do(f, http.MethodDelete, "/admin/user/gone-sub-id"); code != http.StatusOK {
			t.Fatalf("delete: %d %s", code, b)
		}
		if n := open.Load(); n != 0 {
			t.Errorf("transactions open while the provider is asked: %d, want 0", n)
		}
	})

	t.Run("provider error", func(t *testing.T) {
		f := setup(t)
		f.h.SetKeycloak(keycloakStandIn(t, func(int) int { return http.StatusInternalServerError }))
		if code, b := do(f, http.MethodDelete, "/admin/user/gone-sub-id"); code != http.StatusBadGateway {
			t.Errorf("delete with the provider failing: %d %s, want 502", code, b)
		}
		untouched(t, f)
	})

	t.Run("database part failed, then sent again", func(t *testing.T) {
		f := setup(t)
		f.h.SetKeycloak(keycloakStandIn(t, func(n int) int {
			if n == 1 {
				return http.StatusNoContent
			}
			return http.StatusNotFound
		}))
		allow := refuseUserDeletes(t, f.db)
		if code, b := do(f, http.MethodDelete, "/admin/user/gone-sub-id"); code != http.StatusInternalServerError || strings.Contains(b, "refused by the test") {
			t.Errorf("first delete: %d %s, want 500 without the database's words", code, b)
		}
		untouched(t, f) // the memberships went back with the row
		allow()
		if code, b := do(f, http.MethodDelete, "/admin/user/gone-sub-id"); code != http.StatusOK {
			t.Errorf("retry: %d %s, want 200", code, b)
		}
		if n := projectsOf(f, "gone-sub"); n != 0 {
			t.Errorf("projects after the retry: %d, want 0", n)
		}
	})
}
