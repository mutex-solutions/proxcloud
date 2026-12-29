//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
)

// ownerRoleFixture is an organization with custom roles and a project: olga owns both, hr manages members only, lead holds
// project:* only, full holds all that an ADMIN holds through a custom role, mia is an ordinary member, pat is not on the
// project, adam is an ADMIN of the organization and not on the project, pia is a plain member and a project OWNER, ghost is
// a project OWNER who is not in the organization.
func ownerRoleFixture(t *testing.T) (*authzFixture, string) {
	t.Helper()
	ctx := context.Background()
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"olga": rbac.RoleOwner, "adam": rbac.RoleAdmin, "mia": rbac.RoleMember,
		"pia": rbac.RoleMember, "pat": rbac.RoleMember})
	f.person("hr", "lead", "full", "ghost")
	for sub, role := range map[string]*org.Role{
		"hr":   {Name: "STAFFING", Permissions: []string{rbac.OrganizationRead, rbac.ProjectManageMembers}},
		"lead": {Name: "LEAD", Permissions: []string{rbac.OrganizationRead, "project:*"}},
		"full": {Name: "FULL", Permissions: rbac.RolePermissions(rbac.RoleAdmin)},
	} {
		role.OrganizationID = o
		if _, err := f.orgs.InsertRole(ctx, role); err != nil {
			t.Fatal(err)
		}
		if _, err := f.orgs.AddMember(ctx, o, sub, role.Name); err != nil {
			t.Fatal(err)
		}
	}
	p, err := f.projects.Insert(ctx, &project.Project{Name: "prod", Status: project.StatusEnabled, OrganizationID: o,
		Memberships: []project.Membership{{Sub: "olga", Role: project.RoleOwner}, {Sub: "pia", Role: project.RoleOwner},
			{Sub: "ghost", Role: project.RoleOwner}, {Sub: "hr", Role: project.RoleMember}, {Sub: "lead", Role: project.RoleMember},
			{Sub: "full", Role: project.RoleMember}, {Sub: "mia", Role: project.RoleMember}},
		Services: []any{}, CustomInfo: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	return f, p.ID
}

// The project role OWNER is given, changed and taken away only by somebody who holds all that it holds.
// project:manage_members is enough for the role MEMBER.
func TestProjectOwnerRoleNeedsWhatItHolds(t *testing.T) {
	f, id := ownerRoleFixture(t)
	members := "/project/" + id + "/members"
	before, _ := json.Marshal(f.project(id).Memberships)

	for _, sub := range []string{"hr", "lead"} {
		for _, c := range []struct{ name, method, path, body string }{
			{"give it to oneself", http.MethodPut, members + "/" + sub + "/role", `{"role":"OWNER"}`},
			{"give it to a member", http.MethodPut, members + "/mia/role", `{"role":"OWNER"}`},
			{"add an owner", http.MethodPost, members, `{"userSub":"pat","role":"OWNER"}`},
			{"take it from an owner", http.MethodPut, members + "/olga/role", `{"role":"MEMBER"}`},
			{"remove an owner", http.MethodDelete, members + "?sub=olga", ""},
			{"remove an owner who left", http.MethodDelete, members + "?sub=ghost", ""},
		} {
			code, body := f.do(sub, c.method, c.path, c.body)
			var out struct {
				Errors struct{ Details rbac.Refusal }
			}
			_ = json.Unmarshal([]byte(body), &out)
			d := out.Errors.Details
			if code != http.StatusForbidden || d.Code != rbac.CodePermissionMissing || d.Project == nil || d.Project.ID != id ||
				d.Permission == "" || rbac.Matches([]string{rbac.OrganizationRead, rbac.ProjectManageMembers}, d.Permission) {
				t.Errorf("%s: %s: %d %s", sub, c.name, code, body)
			}
		}
	}
	if after, _ := json.Marshal(f.project(id).Memberships); string(after) != string(before) {
		t.Fatalf("a refused request changed the members: %s, before %s", after, before)
	}

	// MEMBER stays open to who manages the members. No role is MEMBER, and there is no third one.
	for _, body := range []string{`{"userSub":"pat","role":"MEMBER"}`, `{"userSub":"pat"}`, `{"userSub":"pat","role":""}`} {
		f.want("hr", http.MethodPost, members, body, 200)
		if got := projectRole(f.project(id), "pat"); got != project.RoleMember {
			t.Fatalf("%s stored the role %q", body, got)
		}
		f.want("hr", http.MethodPut, members+"/pat/role", `{"role":"MEMBER"}`, 200)
		f.want("hr", http.MethodDelete, members+"?sub=pat", "", 200)
	}
	for _, role := range []string{"ADMIN", "owner", "STAFFING"} {
		f.want("olga", http.MethodPost, members, `{"userSub":"pat","role":"`+role+`"}`, 400)
	}

	// Whoever holds it all gives and takes: a project OWNER whatever their organization role, an ADMIN who is not on the
	// project, and a custom role that holds the same.
	for _, sub := range []string{"olga", "pia", "adam", "full"} {
		f.want(sub, http.MethodPut, members+"/mia/role", `{"role":"OWNER"}`, 200)
		f.want(sub, http.MethodPut, members+"/mia/role", `{"role":"MEMBER"}`, 200)
		f.want(sub, http.MethodPost, members, `{"userSub":"pat","role":"OWNER"}`, 200)
		f.want(sub, http.MethodDelete, members+"?sub=pat", "", 400) // an owner is demoted first
		f.want(sub, http.MethodPut, members+"/pat/role", `{"role":"MEMBER"}`, 200)
		f.want(sub, http.MethodDelete, members+"?sub=pat", "", 200)
	}
	f.want("pia", http.MethodDelete, members+"?sub=ghost", "", 200)
}

// A project with no organization has only its own roles.
func TestProjectOwnerRoleWithoutOrganization(t *testing.T) {
	f := newAuthzFixture(t)
	f.person("own", "mem")
	p, err := f.projects.Insert(context.Background(), &project.Project{Name: "alone", Status: project.StatusEnabled,
		Memberships: []project.Membership{{Sub: "own", Role: project.RoleOwner}, {Sub: "mem", Role: project.RoleMember}},
		Services:    []any{}, CustomInfo: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	f.want("mem", http.MethodPut, "/project/"+p.ID+"/members/mem/role", `{"role":"OWNER"}`, 403)
	f.want("own", http.MethodPut, "/project/"+p.ID+"/members/mem/role", `{"role":"OWNER"}`, 200)
}

// The rule holds for the project as it is when the write happens: a role taken away while a request waits is gone for that
// request, and no write of the project from an earlier read brings it back.
func TestProjectOwnerRoleIsDecidedOnTheStoredRow(t *testing.T) {
	for _, c := range []struct {
		name, sub, method, path, body string
		status                        int
	}{
		{"give", "pia", http.MethodPut, "/members/mia/role", `{"role":"OWNER"}`, 403},
		{"add", "pia", http.MethodPost, "/members", `{"userSub":"pat","role":"OWNER"}`, 403},
		{"take", "pia", http.MethodPut, "/members/olga/role", `{"role":"MEMBER"}`, 403},
		{"rename", "pia", http.MethodPost, "/rename", `{"name":"other"}`, 200},
		{"schedule deletion", "pia", http.MethodDelete, "", "", 200},
		{"move", "olga", http.MethodPut, "/organization", `{"organizationId":"OTHER"}`, 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, id := ownerRoleFixture(t)
			other := f.org("other", map[string]string{"olga": rbac.RoleOwner, "pia": rbac.RoleAdmin, "mia": rbac.RoleMember})
			body := strings.Replace(c.body, "OTHER", other, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			code := make(chan int, 1)
			// pia's role is taken away in a transaction that commits only once the request waits for the row.
			if err := f.db.WithTx(ctx, func(tc context.Context) error {
				if _, err := f.db.C("project").MergeIntoArray(tc, pgdoc.M{"_id": id}, "memberships",
					pgdoc.M{"sub": "pia"}, pgdoc.M{"role": project.RoleMember}); err != nil {
					return err
				}
				go func() {
					got, _ := f.do(c.sub, c.method, "/project/"+id+c.path, body)
					code <- got
				}()
				for waiting := 0; waiting == 0; time.Sleep(20 * time.Millisecond) {
					if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).
						Scan(&waiting); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := <-code; got != c.status {
				t.Errorf("%d, want %d", got, c.status)
			}
			got := f.project(id)
			for sub, want := range map[string]string{"pia": project.RoleMember, "olga": project.RoleOwner, "mia": project.RoleMember, "pat": ""} {
				if role := projectRole(got, sub); role != want {
					t.Errorf("%s is %q, want %q", sub, role, want)
				}
			}
		})
	}
}
