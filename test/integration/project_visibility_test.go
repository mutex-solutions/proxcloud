//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/affiliate"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sse"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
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

// asMissing sends one request about a project and the same about one that does not exist, and says whether the answers are
// one and the same.
func (f *authzFixture) asMissing(sub, method, path, body, projectID string) (code int, same bool, answers string) {
	f.t.Helper()
	code, got := f.do(sub, method, path, body)
	missing := strings.NewReplacer(projectID, noSuchProject)
	wantCode, want := f.do(sub, method, missing.Replace(path), missing.Replace(body))
	return code, code == wantCode && missing.Replace(got) == want,
		fmt.Sprintf("%s %s as %s: %d %s\na project that does not exist: %d %s", method, path, sub, code, got, wantCode, want)
}

// sameAsMissing is asMissing that wants one answer.
func (f *authzFixture) sameAsMissing(sub, method, path, body, projectID string) (code int) {
	f.t.Helper()
	code, same, answers := f.asMissing(sub, method, path, body, projectID)
	if !same {
		f.t.Error(answers)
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

// projectRoute is one operation that names a project: in its path, or in its body when that is not "{}".
type projectRoute struct{ method, route, query, body string }

func (r projectRoute) String() string { return r.method + " " + r.route }

var routeParameter = regexp.MustCompile(`\{[^}]+\}|\*`)

func (r projectRoute) on(projectID string) (path, body string) {
	path = strings.Replace(r.route, "{projectId}", projectID, 1)
	if path == r.route {
		path = strings.Replace(path, "/project/{id}", "/project/"+projectID, 1)
	}
	return routeParameter.ReplaceAllString(path, "x1") + r.query, strings.ReplaceAll(r.body, "{projectId}", projectID)
}

func namesAProject(route string) bool {
	return strings.Contains(route, "{projectId}") || strings.Contains(route, "/project/{id}")
}

// everyProjectRoute switches on what the fixture's routes need to reach their check of the project, mounts the handlers
// outside the project's that name one, and lists all operations that do.
func (f *authzFixture) everyProjectRoute(projects ...string) (routes []projectRoute) {
	t := f.t
	t.Helper()
	f.session = httpx.RequestContext{Issuer: "customer", Azp: "console", SSOScope: true, SignInExpiry: time.Now().Add(time.Hour)}
	f.projH.SetProjectTokens(f.db.C("project_tokens"), 90)
	f.projH.SetProjectMetrics(true)
	f.projH.SetRegistryTokens(f.db.C("registry_tokens"))
	f.projH.SetSandboxKeys(f.db.C("sandbox_api_keys"))
	f.projH.SetSandboxTemplates(f.db.C("sandbox_templates"))
	f.projH.SetProjectMetrics(true)
	f.projH.SetFunctions(func(*externalservice.ExternalService) (*function.Service, error) {
		return nil, errors.New("no cluster")
	},
		f.db.C("functions"), f.db.C("function_deployments"), f.db.C("function_hosts"), nil)
	f.projH.SetKamaji(func(*externalservice.ExternalService) (*kamaji.Service, error) { return nil, errors.New("no cluster") })
	users := user.NewRepo(f.db)
	f.projH.SetVaultGuard(sso.NewService(sso.NewRepo(f.db), nil, nil, f.orgs, f.orgPolicy, users, nil, nil, nil, slog.Default(),
		sso.Options{MainIssuer: f.session.Issuer}), f.session.Azp)
	affiliate.NewHandler(affiliate.NewRepo(f.db), f.projSvc, f.orgSvc, f.billing, users).Routes(f.router)
	org.NewBillingHandler(f.orgSvc, f.orgPolicy, f.billing, nil, nil, nil, nil, nil, "", users, nil).Routes(f.router)
	f.eventStream(sse.NewPool())

	mustInsert(t, f.db, "platformConfiguration", pgdoc.M{"_id": "site", "access": pgdoc.M{"grants": true, "workloadIdentity": true}})

	// Coding tasks are on for every project.
	// GitHub builds are on for these projects, with a registered app. They are off for noSuchProject, as on a real site.
	enc := textcrypt.New("test-key")
	keys, err := textcrypt.NewBlobKeys("k1", map[string]string{"k1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	allow := strings.Join(projects, ",")
	if err := errors.Join(f.projH.ConfigureGitHubLinks(t.Context(), f.db, enc, keys, "https://console.example.invalid", allow),
		f.projH.ConfigureFunctionBuilds(allow),
		f.projH.ConfigureCoding(t.Context(), f.db, keys, durablejobs.New(f.db), "*"),
		f.projH.ConfigureCodingLinks(t.Context(), f.db, enc, keys, "https://console.example.invalid", "*")); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "thirdPartyIntegration", pgdoc.M{"_id": "github-app-builds", "thirdParty": "GitHubApp", "generation": "g",
		"config": pgdoc.M{"purpose": "builds", "appId": 7, "clientId": "client-id", "slug": "builds"},
		"secret": pgdoc.M{"clientSecret": enc.Encrypt("client-secret"),
			"privateKey": enc.Encrypt(string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))}})

	err = chi.Walk(f.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if r := (projectRoute{method: method, route: route, body: "{}"}); namesAProject(route) {
			switch r.String() { // the two that ask which GitHub app is meant
			case "GET /project/{id}/github":
				r.query = "?purpose=builds"
			case "POST /project/{id}/github/connect":
				r.body = `{"purpose":"builds"}`
			}
			routes = append(routes, r)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return append(routes, projectRoute{method: http.MethodPost, route: "/project-invites/invite",
		body: `{"email":"guest@example.invalid","projectId":"{projectId}"}`})
}

func (f *authzFixture) eventStream(pool *sse.Pool) {
	stream := sse.NewHandler(pool)
	stream.SetMembership(func(ctx context.Context, sub, id string) (bool, error) {
		return f.projSvc.IsProjectMember(ctx, id, sub)
	})
	stream.Routes(f.router)
}

// Every route that names a project answers somebody who is not in it as if it did not exist, whatever their role in the
// organization grants. What an access grant opens is in testdata/grant_routes.txt, for every route.
func TestEveryProjectRouteHidesAProject(t *testing.T) {
	f, orgID, other, closed, holders := hiddenProject(t)
	// "other" is a second project of the organization, where none of these people is either.
	people := []string{"outsider", "plain", "viewer", "editor", "full", "server", "ended"}
	f.person(people...)
	hour := time.Now().UTC().Add(-time.Hour)
	for sub, g := range map[string]*access.Grant{"plain": nil, "viewer": {Level: "read"}, "editor": {Level: "manage"}, "full": {Level: "full"},
		"server": {Level: "operate", ResourceID: "x1"}, "ended": {Level: "full", ExpiresAt: &hour}} {
		if _, err := f.orgs.AddMember(t.Context(), orgID, sub, rbac.RoleMember); err != nil {
			t.Fatal(err)
		}
		if g != nil {
			g.OrganizationID, g.ProjectID, g.Principal = orgID, closed, access.Principal{Type: "user", ID: sub}
			g.MembershipID = f.grantMembership(orgID, sub).ID
			putDecisionGrant(t, f.orgs.Access(), *g)
		}
	}
	type line struct {
		classes []string
		public  bool
	}
	table := map[string]line{}
	data, err := os.ReadFile("testdata/grant_routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	for text := range strings.Lines(string(data)) {
		if row := strings.Fields(text); len(row) > 0 && row[0] != "#" {
			if len(row) < 9 || len(row) > 9 && (row[9] != "public:" || len(row) < 11) {
				t.Fatalf("a line is METHOD /route and seven classes, then perhaps public: and a reason: %s", text)
			}
			table[row[0]+" "+row[1]] = line{row[2:9], len(row) > 9}
		}
	}

	routes := f.everyProjectRoute(closed, other)
	walked := map[string]bool{}
	for _, r := range routes {
		label := r.String()
		walked[label] = true
		want, known := table[label]
		path, body := r.on(closed)
		for _, sub := range holders {
			if code := f.sameAsMissing(sub, r.method, path, body, closed); code != 404 && code != 403 && !want.public {
				t.Errorf("%s as %s: %d", label, sub, code)
			}
		}
		// 404: the answer about a project that does not exist. 403: the right is missing. in: whatever comes after the check.
		class := func(sub, projectID string, hidden bool) string {
			path, body := r.on(projectID)
			code, same, answers := f.asMissing(sub, r.method, path, body, projectID)
			if hidden && !same {
				t.Error(answers)
			}
			switch {
			case code == http.StatusNotFound && same:
				return "404"
			case code == http.StatusForbidden && (same || strings.Contains(answers, rbac.CodePermissionMissing)):
				return "403" // any other 403 is about the offer, and comes later
			}
			if hidden && !want.public {
				t.Errorf("past the check of the project: %s", answers)
			}
			return "in"
		}
		got := make([]string, len(people))
		for i, sub := range people {
			granted := sub == "viewer" || sub == "editor" || sub == "full"
			got[i] = class(sub, closed, !granted)
			if elsewhere := class(sub, other, true); elsewhere != got[0] {
				t.Errorf("%s as %s in another project: %s, want %s", label, sub, elsewhere, got[0])
			}
		}
		if !known || !slices.Equal(got, want.classes) {
			t.Errorf("testdata/grant_routes.txt says %v; the line for what happens is\n%s %s", want.classes, label, strings.Join(got, " "))
		}
	}
	// A request that is wrong in itself tells nothing either.
	for _, sub := range append([]string{"outsider", "plain", "server", "ended"}, holders...) {
		for _, body := range []string{"", `{"purpose":1}`} {
			if code := f.sameAsMissing(sub, http.MethodPost, "/project/"+closed+"/github/connect", body, closed); code != http.StatusNotFound {
				t.Errorf("GitHub connect with the body %q as %s: %d, want 404", body, sub, code)
			}
		}
	}
	f.want("full", http.MethodPost, "/project/"+closed+"/github/connect", `{"purpose":1}`, 400)
	for label := range table {
		if !walked[label] {
			t.Errorf("testdata/grant_routes.txt: no such route: %s", label)
		}
	}
	if len(routes) < 190 {
		t.Errorf("only %d routes: the walk proves too little", len(routes))
	}

	// The list of the real router: a handler that this fixture forgets fails here.
	data, err = os.ReadFile("../../internal/server/testdata/project_token_routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	for text := range strings.Lines(string(data)) {
		row := strings.Fields(text)
		route, ok := strings.CutPrefix(row[0], "/api/v1")
		if !ok || strings.HasPrefix(route, "/admin/") || !namesAProject(route) {
			continue
		}
		for _, op := range row[1:] {
			method, _, _ := strings.Cut(op, "=")
			method, _, _ = strings.Cut(method, ":")
			if !walked[method+" "+route] {
				t.Errorf("mount %s %s on the fixture (everyProjectRoute)", method, route)
			}
		}
	}
}
