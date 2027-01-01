//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

// hiddenProject is an organization with two projects: everybody is in "open", and only olga is in "closed". The others
// hold project permissions through a custom role of the organization, each with another pattern.
func hiddenProject(t *testing.T) (f *authzFixture, orgID, open, closed string, holders []string) {
	t.Helper()
	ctx := context.Background()
	f = newAuthzFixture(t)
	orgID = f.org("acme", map[string]string{"olga": rbac.RoleOwner})
	in := []project.Membership{{Sub: "olga", Role: project.RoleOwner}}
	for sub, permission := range map[string]string{"staffing": rbac.ProjectManageMembers, "lead": "project:*", "all": "*"} {
		role := strings.ToUpper(sub)
		if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: orgID, Name: role, Permissions: []string{rbac.OrganizationRead, permission}}); err != nil {
			t.Fatal(err)
		}
		f.person(sub)
		if _, err := f.orgs.AddMember(ctx, orgID, sub, role); err != nil {
			t.Fatal(err)
		}
		in, holders = append(in, project.Membership{Sub: sub, Role: project.RoleMember}), append(holders, sub)
	}
	insert := func(name string, members []project.Membership) string {
		p, err := f.projects.Insert(ctx, &project.Project{Name: name, Status: project.StatusEnabled, OrganizationID: orgID,
			Memberships: members, Services: []any{}, CustomInfo: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	return f, orgID, insert("open", in), insert("closed", in[:1]), holders
}

// noSuchProject has the form of an id and is none.
const noSuchProject = "00000000000000000000beef"

// sameAsMissing sends one request about a project and the same about one that does not exist, and wants one answer.
func (f *authzFixture) sameAsMissing(sub, method, path, body, projectID string) (code int) {
	f.t.Helper()
	code, got := f.do(sub, method, path, body)
	missing := strings.NewReplacer(projectID, noSuchProject)
	wantCode, want := f.do(sub, method, missing.Replace(path), missing.Replace(body))
	if code != wantCode || missing.Replace(got) != want {
		f.t.Errorf("%s %s as %s: %d %s\na project that does not exist: %d %s", method, path, sub, code, got, wantCode, want)
	}
	return code
}

// A role of the organization opens the projects its holder is in. Inviting to another one, and reading or revoking its
// invitations, answers as if it did not exist.
func TestInvitationsOfAProjectTheCallerIsNotIn(t *testing.T) {
	f, orgID, open, closed, holders := hiddenProject(t)
	ctx := context.Background()
	f.person("newcomer", "early", "byoperator", "late")
	f.sendInvite("olga", "/project-invites/invite", `{"email":"newcomer@example.invalid","projectId":"`+closed+`"}`)
	pending := func(projectID string) (ids []string) {
		t.Helper()
		_, out := f.do("olga", http.MethodGet, "/project-invites/project/"+projectID, "")
		var env struct {
			Data struct {
				Invites []struct {
					ID string `json:"id"`
				} `json:"invites"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		for _, inv := range env.Data.Invites {
			ids = append(ids, inv.ID)
		}
		return ids
	}
	ids := pending(closed)
	if len(ids) != 1 {
		t.Fatalf("fixture: %v", ids)
	}
	for _, sub := range holders {
		for _, c := range []struct{ method, path, body string }{
			{http.MethodPost, "/project-invites/invite", `{"email":"` + sub + `@example.invalid","projectId":"` + closed + `"}`},
			{http.MethodGet, "/project-invites/project/" + closed, ""},
			{http.MethodDelete, "/project-invites/project/" + closed + "/" + ids[0], ""},
		} {
			if code := f.sameAsMissing(sub, c.method, c.path, c.body, closed); code != http.StatusNotFound {
				t.Errorf("%s %s as %s: %d, want 404", c.method, c.path, sub, code)
			}
		}
	}
	if got := pending(closed); len(got) != 1 || got[0] != ids[0] {
		t.Errorf("the invitations of the project changed: %v, before %v", got, ids)
	}

	// Sent by somebody outside the project before this was checked: it lets nobody in, not into the organization either.
	if _, err := f.db.C("projectInvite").InsertOne(ctx, pgdoc.M{"email": "early@example.invalid", "projectId": closed, "token": "early-token",
		"invitedBy": "staffing", "expiresAt": time.Now().UTC().Add(time.Hour), "deliveryMode": "legacy"}); err != nil {
		t.Fatal(err)
	}
	f.want("early", http.MethodPost, "/project-invites/accept/early-token", "", 403)
	if f.project(closed).IsMember("early") || f.role(orgID, "early") != "" {
		t.Error("an invitation from outside the project let somebody in")
	}

	// The operator console's invitation has no sender to ask.
	if err := f.invites.InviteToProject(ctx, &user.User{Sub: "byoperator"}, "byoperator@example.invalid", closed); err != nil {
		t.Fatal(err)
	}
	_, mine := f.do("byoperator", http.MethodGet, "/project-invites/mine", "")
	var env struct {
		Data []struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(mine), &env); err != nil || len(env.Data) != 1 {
		t.Fatalf("%v: %s", err, mine)
	}
	f.want("byoperator", http.MethodPost, "/project-invites/accept/"+env.Data[0].Token, "", 202)

	// In a project they are in, the same people invite, list and revoke as before, until they leave it.
	for _, sub := range holders {
		token := f.sendInvite(sub, "/project-invites/invite", `{"email":"newcomer@example.invalid","projectId":"`+open+`"}`)
		ids := pending(open)
		f.want(sub, http.MethodGet, "/project-invites/project/"+open, "", 200)
		f.want(sub, http.MethodDelete, "/project-invites/project/"+open+"/"+ids[0], "", 200)
		f.want("newcomer", http.MethodPost, "/project-invites/accept/"+token, "", 404)
	}
	late := f.sendInvite("staffing", "/project-invites/invite", `{"email":"late@example.invalid","projectId":"`+open+`"}`)
	token := f.sendInvite("staffing", "/project-invites/invite", `{"email":"newcomer@example.invalid","projectId":"`+open+`"}`)
	f.want("newcomer", http.MethodPost, "/project-invites/accept/"+token, "", 202)
	if projectRole(f.project(open), "newcomer") != project.RoleMember {
		t.Error("an invitation of a member who manages the members did not let its person in")
	}
	f.want("olga", http.MethodDelete, "/project/"+open+"/members?sub=staffing", "", 200)
	f.want("late", http.MethodPost, "/project-invites/accept/"+late, "", 403)
}

// Every route that names a project answers somebody who is not in it as if it did not exist, whatever their role in the
// organization grants.
func TestEveryProjectRouteHidesAProject(t *testing.T) {
	f, _, _, closed, holders := hiddenProject(t)
	f.projH.SetProjectTokens(f.db.C("project_tokens"), 90)
	f.projH.SetRegistryTokens(f.db.C("registry_tokens"))
	f.projH.SetSandboxKeys(f.db.C("sandbox_api_keys"))
	f.projH.SetSandboxTemplates(f.db.C("sandbox_templates"))
	parameter := regexp.MustCompile(`\{[^}]+\}|\*`)
	hidden, routes := 0, 0
	err := chi.Walk(f.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		path := strings.Replace(route, "{projectId}", closed, 1)
		if strings.HasPrefix(route, "/project/{id}") {
			path = strings.Replace(route, "{id}", closed, 1)
		}
		if path == route {
			return nil
		}
		path = parameter.ReplaceAllString(path, "x1")
		routes++
		for _, sub := range holders {
			switch code := f.sameAsMissing(sub, method, path, "{}", closed); {
			case code == http.StatusNotFound:
				hidden++
			case code < 400:
				t.Errorf("%s %s as %s: %d", method, route, sub, code)
			default:
				t.Logf("%s %s as %s: %d", method, route, sub, code)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d routes, %d answers of 404", routes, hidden)
	if routes < 150 || hidden < 400 {
		t.Errorf("only %d routes and %d answers of 404: the walk proves too little", routes, hidden)
	}
}
