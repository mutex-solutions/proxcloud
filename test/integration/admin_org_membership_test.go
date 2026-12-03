//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// TestOperatorMembershipWritesKeepTheOrganizationRules: the operator console writes organization and project
// memberships under the rules the customer console keeps: the organization keeps an owner, a person who comes back
// starts with no project rows, and a project membership is given to members of the organization only.
func TestOperatorMembershipWritesKeepTheOrganizationRules(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	for _, u := range []pgdoc.M{
		{"_id": "u-owner", "sub": "owner", "email": "owner@example.invalid"},
		{"_id": "u-mia", "sub": "mia", "email": "mia@example.invalid"},
		{"_id": "u-ghost", "sub": "ghost", "email": "ghost@example.invalid"},
		{"_id": "u-out", "sub": "out", "email": "out@example.invalid"},
	} {
		mustInsert(t, db, "users", u)
	}
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp1"})
	orgs := org.NewRepo(db)
	for _, id := range []string{"o1", "o2"} {
		mustInsert(t, db, "organization", pgdoc.M{"_id": id, "name": id, "billingProfileId": "bp1"})
		for sub, role := range map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember} {
			if _, err := orgs.AddMember(ctx, id, sub, role); err != nil {
				t.Fatal(err)
			}
		}
	}
	// ghost left the organization before #586, which left their project OWNER row behind.
	mustInsert(t, db, "project", pgdoc.M{"_id": "p-old", "name": "old", "organizationId": "o1", "status": "ENABLED",
		"memberships": []any{pgdoc.M{"sub": "owner", "role": "OWNER"}, pgdoc.M{"sub": "ghost", "role": "OWNER"}}})

	const iss, cid = "test-iss", "test-cid"
	h := admin.NewHandler(admin.NewRepo(db), nil, user.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, "", iss, cid)
	r := chi.NewRouter()
	h.Routes(r)
	do := func(method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	want := func(t *testing.T, method, path, body string, code int) {
		t.Helper()
		if got, out := do(method, path, body); got != code {
			t.Fatalf("%s %s %s: want %d, got %d %s", method, path, body, code, got, out)
		}
	}
	role := func(t *testing.T, sub string) string {
		t.Helper()
		m, err := orgs.FindMember(ctx, "o1", sub)
		if err != nil || m == nil {
			t.Fatalf("member %s: %v %v", sub, m, err)
		}
		return m.Role()
	}
	memberships := func(t *testing.T, id string) []project.Membership {
		t.Helper()
		var p project.Project
		if found, err := db.C("project").Get(ctx, id, &p); err != nil || !found {
			t.Fatalf("project %s: %v %v", id, found, err)
		}
		return p.Memberships
	}

	t.Run("the only owner cannot be demoted", func(t *testing.T) {
		want(t, http.MethodPut, "/admin/organizations/o1/member/owner/role", `{"role":"MEMBER"}`, http.StatusBadRequest)
		want(t, http.MethodPut, "/admin/organizations/o1/member/owner/role", `{"role":"ADMIN"}`, http.StatusBadRequest)
		if got := role(t, "owner"); got != rbac.RoleOwner {
			t.Fatalf("the only owner is now %q", got)
		}
		want(t, http.MethodPut, "/admin/organizations/o1/member/nobody/role", `{"role":"MEMBER"}`, http.StatusNotFound)
		want(t, http.MethodPut, "/admin/organizations/o1/member/mia/role", `{"role":"ADMIN"}`, http.StatusOK)
		if got := role(t, "mia"); got != rbac.RoleAdmin {
			t.Fatalf("mia is %q, want ADMIN", got)
		}
		// The operator still makes owners, so the owner steps down once there is a second one.
		want(t, http.MethodPut, "/admin/organizations/o1/member/mia/role", `{"role":"OWNER"}`, http.StatusOK)
		want(t, http.MethodPut, "/admin/organizations/o1/member/owner/role", `{"role":"ADMIN"}`, http.StatusOK)
		if got := role(t, "owner"); got != rbac.RoleAdmin {
			t.Fatalf("owner is %q, want ADMIN", got)
		}
	})

	t.Run("a former member added again does not get the old project rows back", func(t *testing.T) {
		want(t, http.MethodPost, "/admin/organizations/o1/member", `{"userId":"u-ghost","role":"MEMBER"}`, http.StatusOK)
		if got := role(t, "ghost"); got != rbac.RoleMember {
			t.Fatalf("ghost is %q, want MEMBER", got)
		}
		for _, m := range memberships(t, "p-old") {
			if m.Sub == "ghost" {
				t.Fatalf("the old row came back: %+v", m)
			}
		}
	})

	t.Run("project create gives memberships to members of the organization only", func(t *testing.T) {
		want(t, http.MethodPost, "/admin/project", `{"projectName":"new","organizationId":"o2","userIds":["u-out"]}`,
			http.StatusBadRequest)
		if n, err := db.C("project").Count(ctx, pgdoc.M{"name": "new"}); err != nil || n != 0 {
			t.Fatalf("a refused create wrote %d projects: %v", n, err)
		}
		code, body := do(http.MethodPost, "/admin/project", `{"projectName":"new","organizationId":"o2","userIds":["u-mia"]}`)
		if code != http.StatusOK {
			t.Fatalf("create with a member: %d %s", code, body)
		}
		var created project.Project
		if found, err := db.C("project").FindOne(ctx, pgdoc.M{"name": "new"}, &created); err != nil || !found {
			t.Fatalf("created project: %v %v", found, err)
		}
		got := map[string]string{}
		for _, m := range created.Memberships {
			got[m.Sub] = m.Role
		}
		if len(got) != 2 || got["owner"] != "OWNER" || got["mia"] != "MEMBER" {
			t.Fatalf("memberships %v", got)
		}
	})
}
