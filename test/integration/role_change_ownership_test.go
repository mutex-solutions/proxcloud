//go:build integration

package integration

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A custom role that is reduced or deleted takes project OWNER from everybody who holds it, as a change of the member's
// role with the same loss does, on the organization's routes and on the operator's. A change that takes nothing away
// leaves it, and nobody with another role or in another organization is touched.
func TestReducedOrDeletedRoleResetsProjectOwners(t *testing.T) {
	const iss, cid = "test-iss", "test-cid"
	f := newAuthzFixture(t)
	ctx := context.Background()
	operator := chi.NewRouter()
	admin.NewHandler(admin.NewRepo(f.db), nil, user.NewRepo(f.db), nil, nil, nil, nil, nil,
		audit.NewService(audit.NewRepo(f.db), slog.Default()), nil, "", iss, cid).Routes(operator)

	routes := map[string]func(method, orgID, roleID, body string) (int, string){
		"organization": func(method, orgID, roleID, body string) (int, string) {
			return f.do("owner", method, "/organizations/"+orgID+"/roles/"+roleID, body)
		},
		"operator": func(method, orgID, roleID, body string) (int, string) {
			req := httptest.NewRequest(method, "/admin/organizations/"+orgID+"/roles/"+roleID, strings.NewReader(body))
			w := httptest.NewRecorder()
			operator.ServeHTTP(w, req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid})))
			return w.Code, w.Body.String()
		},
	}
	for name, call := range routes {
		for _, tc := range []struct {
			change, method, body, want string
		}{
			{"description", http.MethodPut, `{"description":"changed"}`, project.RoleOwner},
			{"added permission", http.MethodPut, `{"permissions":["project:*","organization:read"]}`, project.RoleOwner},
			{"reduced", http.MethodPut, `{"permissions":["organization:read"]}`, project.RoleMember},
			{"deleted", http.MethodDelete, "", project.RoleMember},
		} {
			t.Run(name+" "+tc.change, func(t *testing.T) {
				// Both organizations have a role POWER, and mia holds it in both.
				var orgs, projects, roles []string
				for _, o := range []string{"here", "there"} {
					id := f.org(o, map[string]string{"owner": rbac.RoleOwner, "mia": "POWER", "ada": rbac.RoleAdmin})
					role, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: id, Name: "POWER", Permissions: []string{"project:*"}})
					if err != nil {
						t.Fatal(err)
					}
					p, err := f.projects.Insert(ctx, &project.Project{Name: "prod", Status: project.StatusEnabled, OrganizationID: id,
						Memberships: []project.Membership{{Sub: "mia", Role: project.RoleOwner}, {Sub: "ada", Role: project.RoleOwner}},
						Services:    []any{}, CustomInfo: map[string]any{}})
					if err != nil {
						t.Fatal(err)
					}
					orgs, projects, roles = append(orgs, id), append(projects, p.ID), append(roles, role.ID)
				}
				if code, body := call(tc.method, orgs[0], roles[0], tc.body); code != http.StatusOK {
					t.Fatalf("%d %s", code, body)
				}
				here, there := f.project(projects[0]), f.project(projects[1])
				if got := projectRole(here, "mia"); got != tc.want {
					t.Errorf("the holder of the role is project %s, want %s", got, tc.want)
				}
				if projectRole(here, "ada") != project.RoleOwner || projectRole(there, "mia") != project.RoleOwner {
					t.Errorf("somebody else lost project OWNER: %+v, %+v", here.Memberships, there.Memberships)
				}
			})
		}
	}
}
