//go:build integration

package project

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type fakeGitHubHost struct {
	mux  http.Handler
	next http.RoundTripper
}

func (f fakeGitHubHost) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "api.github.com" && r.URL.Host != "github.com" {
		return f.next.RoundTrip(r)
	}
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w.Result(), nil
}

// Install a local builds registration and a grant for p, but not for any other linked project.
func installBuildGrant(t *testing.T, h *Handler, ctx context.Context, projects string) {
	t.Helper()
	db := h.sbTemplates.DB()
	enc := textcrypt.New("registration-key")
	keys, err := textcrypt.NewBlobKeys("fixture", map[string]string{"fixture": strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ConfigureGitHubLinks(ctx, db, enc, keys, "https://console.example.org", projects); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	app := ghRegistration{ThirdParty: "GitHubApp", Generation: "g", Config: githubapp.Config{Purpose: githubapp.Builds, AppID: 7, ClientID: "client-id", Slug: "builds"}}
	app.Secret.ClientSecret, app.Secret.PrivateKey = enc.Encrypt("client-secret"), enc.Encrypt(private)
	if err := db.C(ghApps).Upsert(ctx, "github-app-builds", app); err != nil {
		t.Fatal(err)
	}
	scope := githubapp.LinkScope{Project: "p", Subject: "owner-p", Generation: "g"}
	sealed, err := h.github.seal(githubapp.Selection{Installations: []githubapp.Installation{{ID: 12, Account: "org", Repositories: []githubapp.Repository{{ID: 34, FullName: "org/repo", DefaultBranch: "main"}}}}}, h.github.aad("grant", scope, ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.C(ghGrants).Upsert(ctx, "p", ghGrant{Revision: "r", Generation: "g", LinkedBy: "owner-p", GrantedAt: time.Now().UTC(), Choices: sealed}); err != nil {
		t.Fatal(err)
	}
}

// The branch picker's list comes from the project's own selection, for a manager's session and only where builds are
// on. A repository outside the selection is refused before GitHub hears of it.
func TestGitHubBranchPicker(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	db := h.sbTemplates.DB()
	if err := db.C("roleDefinition").Ensure(ctx); err != nil { // what the refusal of "reader" names
		t.Fatal(err)
	}
	installBuildGrant(t, h, ctx, "p")
	scope := githubapp.LinkScope{Project: "p", Subject: "owner-p", Generation: "g"}
	calls, status := 0, 200
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/12/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if body, _ := io.ReadAll(r.Body); string(body) != `{"permissions":{"contents":"read"},"repository_ids":[34]}` {
			t.Errorf("token scope %s", body)
		}
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"expires_at":%q,"token":"repo-token","permissions":{"metadata":"read","contents":"read"},"repositories":[{"id":34,"full_name":"org/repo"}]}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("GET /repos/org/repo/branches", func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `[{"name":"main"},{"name":"release/2"},{"name":"HEAD"}]`)
	})
	mux.HandleFunc("/", func(_ http.ResponseWriter, r *http.Request) { t.Errorf("unexpected GitHub call %s", r.URL.Path) })
	before := http.DefaultTransport
	http.DefaultTransport = fakeGitHubHost{mux, before}
	t.Cleanup(func() { http.DefaultTransport = before })

	const chosen = "/project/p/github/branches?linkId=12&repositoryId=34"
	if w := consoleSessionRequest(router, ctx, "owner-p", "GET", chosen, ""); w.Code != 404 || calls != 0 {
		t.Fatalf("a project that may only link: %d after %d GitHub calls", w.Code, calls)
	}
	if err := h.ConfigureFunctionBuilds("p"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sub, path string
		status    int
	}{
		{"owner-p", "/project/p/github/branches?linkId=12&repositoryId=35", 400},
		{"owner-p", "/project/p/github/branches?linkId=13&repositoryId=34", 400},
		{"owner-p", "/project/p/github/branches", 400},
		{"owner-foreign", "/project/foreign/github/branches?linkId=12&repositoryId=34", 404},
		{"outsider", chosen, 404}, {"reader", chosen, 403}, {"", chosen, 403},
	} {
		if w := consoleSessionRequest(router, ctx, tc.sub, "GET", tc.path, ""); w.Code != tc.status || calls != 0 {
			t.Errorf("%q %s: %d after %d GitHub calls, want %d and none", tc.sub, tc.path, w.Code, calls, tc.status)
		}
	}
	w := consoleSessionRequest(router, ctx, "owner-p", "GET", chosen, "")
	var got struct {
		Data struct{ Branches []string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || strings.Join(got.Data.Branches, " ") != "main release/2" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s: want the default and the other branch, without the name a source refuses", w.Code, w.Body)
	}
	status = 503
	if w := consoleSessionRequest(router, ctx, "owner-p", "GET", chosen, ""); w.Code != 502 || !strings.Contains(w.Body.String(), "Could not list the branches") || strings.Contains(w.Body.String(), "repo-token") {
		t.Fatalf("GitHub down: %d %s", w.Code, w.Body)
	}

	// The person who connected GitHub leaves the project and stays in the organization, as a member whose role manages
	// the projects they are in: the background work has the selection until then, and the connection goes with them.
	proj, err := h.svc.GetProjectByID(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	proj.Memberships = append(proj.Memberships, Membership{Sub: "bob", Role: RoleMember})
	if _, err := db.C("organization_members").InsertOne(ctx, pgdoc.M{"organizationId": "org", "sub": "bob", "roles": []string{"MEMBER"}}); err != nil {
		t.Fatal(err)
	}
	scope.Subject = "bob"
	sealed, err := h.github.seal(githubapp.Selection{Installations: []githubapp.Installation{{ID: 12}}}, h.github.aad("grant", scope, ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.C(ghGrants).Upsert(ctx, "p", ghGrant{Revision: "r2", Generation: "g", LinkedBy: "bob", GrantedAt: time.Now().UTC(), Choices: sealed}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if err := db.C("project").Upsert(ctx, "p", proj); err != nil {
			t.Fatal(err)
		}
		if err := h.withBuildApp(ctx, "p", "", func(tc context.Context, step ghStep) error {
			sel, err := step.grant(tc, h.policy)
			if len(sel.Installations) != want {
				t.Errorf("%d installations for the background work, want %d", len(sel.Installations), want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if left, err := db.C(ghGrants).Get(ctx, "p", new(ghGrant)); err != nil || left != (want == 1) {
			t.Fatalf("connection kept: %t, %v", left, err)
		}
		proj.Memberships = proj.Memberships[:len(proj.Memberships)-1]
	}
}

// Projects share the site's App registration. One that waits for its cluster while it holds it must not hold up the
// others, and a rotation still waits for both.
func TestGitHubRegistrationIsShared(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	db := h.sbTemplates.DB()
	installBuildGrant(t, h, ctx, "p,foreign")
	rotate := func(ctx context.Context) error {
		_, err := db.C(ghApps).SetByID(ctx, "github-app-builds", pgdoc.M{"generation": "g2"}, nil)
		return err
	}
	err := h.withBuildApp(ctx, "p", "", func(context.Context, ghStep) error {
		short, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := h.withBuildApp(short, "foreign", "", func(context.Context, ghStep) error { return nil }); err != nil {
			t.Error("another project waits for this one:", err)
		}
		blocked, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		if rotate(blocked) == nil {
			t.Error("the registration changed under a caller that holds it")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rotate(ctx); err != nil {
		t.Fatal(err)
	}
}
