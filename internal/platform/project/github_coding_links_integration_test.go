//go:build integration

package project

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Generated using the original builds grant writer and a synthetic key and selection.
const legacyBuildGrant = `{"generation":"g","linkedBy":"owner-p","grantedAt":"1970-01-01T00:00:01Z","choices":{"key":"fixture","blob":"AXAHYzVku4q0RnRL/M1m0KTHCAg3KRfM5gmS50pkuBs8nZ7zsWD7YUDnM4vVjc0HMyI2RlnMSKoWQMPgY3SKw8h1r7yls6YYJOkOoS29fV41KlDt+uqZJk8zepjl+qd4TY1hzHxCrr9WwH1QAcUUYtnSlQw2LWLx3qjcXswJnKzU4pHWbBq7u4MRzbJACdcUXRgpVvsZoG7gfxaMdiabIStzEUHyFxJQLX1DS7QyZk4="}}`

func TestGitHubCodingLinks(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	db := h.cloud.DB()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	put := func(table, id string, row any) {
		t.Helper()
		must(db.C(table).Upsert(ctx, id, row))
	}
	put("roleDefinition", "reader-role", org.Role{OrganizationID: "org", Name: "NO_PERMISSIONS", Permissions: []string{rbac.ProjectCloudResourceRead}})
	enc := textcrypt.New("registration-key")
	keys, err := textcrypt.NewBlobKeys("fixture", map[string]string{"fixture": strings.Repeat("x", 32)})
	must(err)
	const console = "https://console.example.org"
	must(h.ConfigureCodingLinks(ctx, db, enc, keys, console, "p,*"))
	if h.codingLinks.offers("foreign") || !h.codingLinks.offers("p") {
		t.Fatal("mixed allowlist is not an exact project list")
	}
	must(h.ConfigureCodingLinks(ctx, db, enc, keys, console, "*"))
	if !h.codingLinks.offers("foreign") || h.github.offers("foreign") || h.runnerLinks.offers("foreign") {
		t.Fatal("agents wildcard affected another purpose")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	must(err)
	private := enc.Encrypt(string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	register := func(purpose githubapp.Purpose, id int64, generation string) {
		app := ghRegistration{ThirdParty: "GitHubApp", Generation: generation,
			Config: githubapp.Config{Purpose: purpose, AppID: id, ClientID: string(purpose), Slug: string(purpose)}}
		app.Secret.ClientSecret, app.Secret.PrivateKey = enc.Encrypt("client-secret"), private
		put(ghApps, "github-app-"+string(purpose), app)
	}
	register(githubapp.Agents, 7, "g")
	calls := fakeCodingLinkGitHub(t)

	const connect = "/project/p/github/connect"
	const callback = "/github/callback"
	const agents = "/project/p/github?purpose=agents"
	const builds = "/project/p/github?purpose=builds"
	const runners = "/project/p/github?purpose=runners"
	const branches = "/project/p/github/branches?purpose=agents&linkId=12&repositoryId=35"
	const buildBranches = "/project/p/github/branches?linkId=12&repositoryId=34"
	const agentBody = `{"purpose":"agents","installed":true}`
	type answer struct {
		URL, Purpose, Organization, ProjectID string
		Saved, BuildsEnabled                  bool
		Installations                         []githubapp.Installation
		Branches                              []string
	}
	request := func(rc httpx.RequestContext, method, path, body string, want int) answer {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(httpx.WithRC(ctx, &rc))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d, want %d with no-store", method, path, w.Code, want)
		}
		var result struct{ Data answer }
		must(json.Unmarshal(w.Body.Bytes(), &result))
		return result.Data
	}
	owner := httpx.RequestContext{Sub: "owner-p"}
	state := func(body string, purpose githubapp.Purpose) string {
		t.Helper()
		u, err := url.Parse(request(owner, "POST", connect, body, 200).URL)
		must(err)
		s := u.Query().Get("state")
		if githubapp.StatePurpose(s) != purpose || githubapp.StateProject(s) != "p" {
			t.Fatalf("bad state scope for %s", purpose)
		}
		return s
	}
	exchange := func(state, code string) string { return fmt.Sprintf(`{"state":%q,"code":%q}`, state, code) }
	choice := func(state string, repo int) string {
		return fmt.Sprintf(`{"state":%q,"repositoryIds":[%d]}`, state, repo)
	}
	checkRepo := func(got answer, purpose string, id int64) {
		t.Helper()
		if got.Purpose != purpose || len(got.Installations) != 1 || len(got.Installations[0].Repositories) != 1 || got.Installations[0].Repositories[0].ID != id {
			t.Fatalf("wrong selection for %s", purpose)
		}
	}
	checkBranches := func(path string) {
		t.Helper()
		if got := request(owner, "GET", path, "", 200); !slices.Equal(got.Branches, []string{"main", "release/2"}) {
			t.Fatal("branch picker did not filter invalid names")
		}
	}

	// The agents link works by itself, including when the project cannot queue builds.
	a := state(agentBody, githubapp.Agents)
	if got := request(httpx.RequestContext{Sub: "owner-foreign"}, "GET", "/project/foreign/github?purpose=agents", "", 200); got.Installations == nil || len(got.Installations) != 0 {
		t.Fatal("another allowed project must have an empty selection")
	}
	before := *calls
	for _, identity := range []struct {
		rc     httpx.RequestContext
		status int
	}{
		{httpx.RequestContext{Sub: "owner-foreign"}, 404},
		{httpx.RequestContext{Sub: "reader"}, 403},
		{httpx.RequestContext{Sub: owner.Sub, PAT: true}, 403},
		{httpx.RequestContext{Sub: owner.Sub, SigV4KeyID: "fixture"}, 403},
		{httpx.RequestContext{Sub: owner.Sub, ProjectToken: &httpx.ProjectToken{ProjectID: "p", Level: "full"}}, 403},
		{httpx.RequestContext{Sub: owner.Sub, ProjectToken: &httpx.ProjectToken{ProjectID: "p", Level: "full", ServiceAccount: &httpx.ServiceAccount{ID: owner.Sub}}}, 403},
	} {
		request(identity.rc, "POST", connect, agentBody, identity.status)
		request(identity.rc, "POST", callback, exchange(a, "agents"), identity.status)
		request(identity.rc, "POST", callback, choice(a, 35), identity.status)
		request(identity.rc, "GET", agents, "", identity.status)
		request(identity.rc, "GET", branches, "", identity.status)
	}
	if *calls != before {
		t.Fatal("an unauthorized request reached GitHub")
	}
	checkRepo(request(owner, "POST", callback, exchange(a, "agents"), 200), "agents", 35)
	if got := request(owner, "POST", callback, choice(a, 35), 200); !got.Saved || got.ProjectID != "p" || got.Purpose != "agents" {
		t.Fatal("missing agents choice acknowledgment")
	}
	checkRepo(request(owner, "GET", agents, "", 200), "agents", 35)
	checkBranches(branches)
	request(owner, "GET", builds, "", 404)
	request(owner, "GET", runners, "", 404)

	// All three purposes can connect concurrently without overwriting another flow or grant.
	must(h.ConfigureGitHubLinks(ctx, db, enc, keys, console, "*"))
	must(h.ConfigureRunnerLinks(ctx, db, enc, keys, console, "*"))
	if h.github.offers("p") || h.runnerLinks.offers("p") {
		t.Fatal("wildcard leaked to builds or runners")
	}
	must(h.ConfigureGitHubLinks(ctx, db, enc, keys, console, "p"))
	must(h.ConfigureRunnerLinks(ctx, db, enc, keys, console, "p"))
	must(h.ConfigureFunctionBuilds("p"))
	register(githubapp.Builds, 8, "g")
	register(githubapp.Runners, 9, "g")
	var legacy ghGrant
	must(json.Unmarshal([]byte(legacyBuildGrant), &legacy))
	put(ghGrants, "p", legacy)
	checkRepo(request(httpx.RequestContext{Sub: "reader"}, "GET", builds, "", 200), "builds", 34)
	checkBranches(buildBranches)

	a = state(agentBody, githubapp.Agents)
	b := state(`{"purpose":"builds"}`, githubapp.Builds)
	r := state(`{"purpose":"runners","organization":"org"}`, githubapp.Runners)
	before = *calls
	for _, swap := range []struct{ state, from, to string }{{a, "agents", "builds"}, {b, "builds", "agents"}} {
		payload, signature, _ := strings.Cut(swap.state, ".")
		decoded, err := base64.RawURLEncoding.DecodeString(payload)
		must(err)
		forged := strings.Replace(string(decoded), `"purpose":"`+swap.from+`"`, `"purpose":"`+swap.to+`"`, 1)
		request(owner, "POST", callback, exchange(base64.RawURLEncoding.EncodeToString([]byte(forged))+"."+signature, swap.to), 400)
	}
	if *calls != before {
		t.Fatal("a state for another purpose reached GitHub")
	}
	checkRepo(request(owner, "POST", callback, exchange(a, "agents"), 200), "agents", 35)
	checkRepo(request(owner, "POST", callback, exchange(b, "builds"), 200), "", 34)
	request(owner, "POST", callback, choice(a, 34), 400)
	request(owner, "POST", callback, choice(b, 35), 400)
	if got := request(owner, "POST", callback, exchange(r, "runners"), 200); got.Purpose != "runners" || got.Organization != "org" {
		t.Fatal("wrong runner callback result")
	}
	if got := request(owner, "POST", callback, choice(b, 34), 200); !got.Saved || got.Purpose != "" {
		t.Fatal("builds choice acknowledgment changed")
	}
	h.fns = db.C("missing_functions") // Calling refreshBuildSources in the agents save transaction would fail.
	request(owner, "POST", callback, choice(a, 35), 200)
	h.fns = nil
	checkRepo(request(owner, "GET", agents, "", 200), "agents", 35)
	if got := request(owner, "GET", builds, "", 200); !got.BuildsEnabled {
		t.Fatal("agent save changed builds availability")
	} else {
		checkRepo(got, "builds", 34)
	}
	if got := request(owner, "GET", runners, "", 200); got.Purpose != "runners" || got.Organization != "org" {
		t.Fatal("agent save replaced the runners grant")
	}
	checkBranches(branches)
	checkBranches(buildBranches)
	before = *calls
	request(owner, "GET", strings.Replace(branches, "repositoryId=35", "repositoryId=34", 1), "", 400)
	request(owner, "GET", strings.Replace(buildBranches, "repositoryId=34", "repositoryId=35", 1), "", 400)
	if *calls != before {
		t.Fatal("an unselected repository reached GitHub")
	}

	var agentRow, buildRow ghGrant
	for table, row := range map[string]*ghGrant{codingGrants: &agentRow, ghGrants: &buildRow} {
		ok, err := db.C(table).Get(ctx, "p", row)
		if err != nil || !ok {
			t.Fatalf("missing grant in %s: %v", table, err)
		}
	}
	put(codingGrants, "p", buildRow)
	request(owner, "GET", agents, "", 503)
	put(ghGrants, "p", agentRow)
	request(owner, "GET", builds, "", 503)
	put(codingGrants, "p", agentRow)
	put(ghGrants, "p", buildRow)

	before = *calls
	source, err := h.codingSource(ctx, "p", 35)
	if err != nil || source.client == nil || source.repo.ID != 35 || source.installation != 12 || source.linkerID != 42 || source.stamp != agentRow.Revision {
		t.Fatalf("wrong repository authority: %v", err)
	}
	repos, err := h.codingRepositories(ctx, "p")
	if err != nil || len(repos) != 1 || repos[0].ID != 35 || *calls != before {
		t.Fatalf("wrong repository listing or unexpected GitHub call: %v", err)
	}
	noGrant := func() {
		t.Helper()
		if _, err := h.codingSource(ctx, "p", 35); !errors.Is(err, errCodingNoGrant) {
			t.Fatalf("want no grant, got %v", err)
		}
		if repos, err := h.codingRepositories(ctx, "p"); err != nil || len(repos) != 0 {
			t.Fatalf("want empty listing, got %d entries and %v", len(repos), err)
		}
	}
	register(githubapp.Agents, 7, "rotated")
	noGrant()
	register(githubapp.Agents, 7, "g")
	p, err := h.svc.GetProjectByID(ctx, "p")
	must(err)
	p.Status = StatusDeleteInProgress
	put("project", "p", p)
	noGrant()
	p.Status = StatusEnabled
	p.Memberships = []Membership{{Sub: "reader", Role: RoleMember}}
	put("project", "p", p)
	noGrant()
	if ok, err := db.C(codingGrants).Get(ctx, "p", new(ghGrant)); err != nil || ok {
		t.Fatalf("grant survived loss of linker permission: %v", err)
	}
}

func fakeCodingLinkGitHub(t *testing.T) *int {
	t.Helper()
	calls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["code"] != body["client_id"] {
			t.Error("exchange used the wrong registration")
			w.WriteHeader(400)
			return
		}
		fmt.Fprintf(w, `{"access_token":%q,"token_type":"bearer"}`, body["client_id"])
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"id":42}`) })
	mux.HandleFunc("GET /user/installations", func(w http.ResponseWriter, r *http.Request) {
		id := map[string]int{"Bearer agents": 7, "Bearer builds": 8, "Bearer runners": 9}[r.Header.Get("Authorization")]
		fmt.Fprintf(w, `{"total_count":1,"installations":[{"id":12,"app_id":%d,"account":{"login":"org","type":"Organization","id":17}}]}`, id)
	})
	mux.HandleFunc("GET /user/installations/12/repositories", func(w http.ResponseWriter, r *http.Request) {
		id, name := 35, "agent-repo"
		if r.Header.Get("Authorization") == "Bearer builds" {
			id, name = 34, "repo"
		}
		fmt.Fprintf(w, `{"total_count":1,"repositories":[{"id":%d,"full_name":"org/%s","default_branch":"main","private":true}]}`, id, name)
	})
	mux.HandleFunc("GET /orgs/org/actions/runners", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
	})
	mux.HandleFunc("POST /app/installations/12/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		name, id := "", 0
		switch string(b) {
		case `{"permissions":{"contents":"read"},"repository_ids":[34]}`:
			name, id = "repo", 34
		case `{"permissions":{"contents":"read"},"repository_ids":[35]}`:
			name, id = "agent-repo", 35
		default:
			t.Error("branch token was not limited to read access to one selected repository")
		}
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"expires_at":%q,"token":%q,"permissions":{"metadata":"read","contents":"read"},"repositories":[{"id":%d,"full_name":"org/%s"}]}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), name, id, name)
	})
	mux.HandleFunc("GET /repos/org/{repo}/branches", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+r.PathValue("repo") {
			t.Error("branch request used another repository's token")
		}
		fmt.Fprint(w, `[{"name":"main"},{"name":"release/2"},{"name":"HEAD"}]`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unexpected GitHub call")
		w.WriteHeader(404)
	})
	before := http.DefaultTransport
	http.DefaultTransport = fakeGitHubHost{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		mux.ServeHTTP(w, r)
	}), before}
	t.Cleanup(func() { http.DefaultTransport = before })
	return &calls
}

func TestProjectTeardownCodingLinks(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	db := h.cloud.DB()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(h.deleteCoding(ctx, "p"))
	tables := append([]string{codingFlows, codingGrants}, coding.Tables...)
	for _, table := range tables {
		var exists bool
		must(db.Pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists))
		if exists {
			t.Fatal("cleanup created a table while coding tasks were off")
		}
		for _, id := range []string{"p", "foreign"} {
			must(db.C(table).Upsert(ctx, id, pgdoc.M{"projectId": id}))
		}
	}
	p := Project{ID: "p", Status: StatusDeleteInProgress, OrganizationID: "org"}
	must(db.C("project").Upsert(ctx, p.ID, p))
	status := func() string {
		t.Helper()
		got, err := h.svc.GetProjectByID(ctx, p.ID)
		must(err)
		return got.Status
	}
	rowExists := func(table, id string, want bool) {
		t.Helper()
		got, err := db.C(table).Get(ctx, id, new(pgdoc.M))
		if err != nil || got != want {
			t.Fatalf("%s row presence is %t, want %t: %v", table, got, want, err)
		}
	}
	_, err := db.Pool.Exec(ctx, `ALTER TABLE coding_keys RENAME COLUMN doc TO unavailable`)
	must(err)
	if err := h.TeardownProject(ctx, p.ID); err == nil || !strings.Contains(err.Error(), "teardown coding tasks and links") || status() != StatusDeleteInProgress {
		t.Fatalf("project deletion did not stop at coding tasks: %v", err)
	}
	for _, table := range tables[:len(tables)-1] {
		rowExists(table, "p", true) // The failed transaction leaves all rows for retry.
	}
	_, err = db.Pool.Exec(ctx, `ALTER TABLE coding_keys RENAME COLUMN unavailable TO doc`)
	must(err)
	must(h.TeardownProject(ctx, p.ID))
	if status() != StatusDeleted {
		t.Fatal("project deletion did not finish after restoring the table")
	}
	for _, table := range tables {
		rowExists(table, "p", false)
		rowExists(table, "foreign", true)
	}
}
