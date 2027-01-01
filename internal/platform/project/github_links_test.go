package project

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestGitHubProjectDisabled(t *testing.T) {
	h := &Handler{}
	if err := h.ConfigureGitHubLinks(t.Context(), nil, nil, nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := h.ConfigureCodingLinks(t.Context(), nil, nil, nil, "", ""); err != nil || h.codingLinks != nil {
		t.Fatal("coding links enabled by default", err)
	}
	r := chi.NewRouter()
	h.Routes(r)
	for _, tc := range [][2]string{
		{"GET", "/project/p/github?purpose=builds"}, {"GET", "/project/p/github/branches?linkId=1&repositoryId=2"},
		{"GET", "/project/p/github?purpose=agents"}, {"GET", "/project/p/github/branches?purpose=agents&linkId=1&repositoryId=2"},
		{"POST", "/project/p/github/connect"}, {"POST", "/github/callback"},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(tc[0], tc[1], nil))
		if w.Code != 404 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(tc, w.Code)
		}
	}
	if e := h.ConfigureGitHubLinks(t.Context(), nil, nil, nil, "https://console.example.invalid", "p"); e == nil {
		t.Fatal("configured without encryption")
	}
}

func TestGitHubProjectSessionRequired(t *testing.T) {
	h := Handler{github: &gitHubLinks{projects: map[string]bool{"p": true}}}
	for _, rc := range []*httpx.RequestContext{nil, {Sub: ""}, {Sub: "u", PAT: true}, {Sub: "u", ProjectToken: &httpx.ProjectToken{}}, {Sub: "u", SigV4KeyID: "key"}} {
		ctx := httpx.WithRC(t.Context(), rc)
		if e := h.ghStep(ctx, "p", "", nil); e == nil {
			t.Fatal("accepted non-session principal")
		}
	}
	if e := h.ghStep(t.Context(), "other", "", nil); e != ghOff {
		t.Fatal(e)
	}
}

func TestGitHubProjectFlowAndEnvelope(t *testing.T) {
	now := time.Unix(200, 0)
	f := ghFlow{Digest: ghDigest("one"), Expires: 201, Phase: "exchange"}
	if !f.matches("one", "exchange", now) || f.matches("two", "exchange", now) || f.matches("one", "select", now) || f.matches("one", "exchange", now.Add(time.Second)) {
		t.Fatal("flow scope")
	}
	f.Phase = "claimed"
	if f.matches("one", "exchange", now) {
		t.Fatal("exchange claim reused")
	}
	g := gitHubLinks{prefix: "github/builds/v1"}
	g.keys, _ = textcrypt.NewBlobKeys("fixture", map[string]string{"fixture": strings.Repeat("x", 32)})
	scope := githubapp.LinkScope{Subject: "s", Project: "p", Generation: "g"}
	sel := githubapp.Selection{UserID: 42, Installations: []githubapp.Installation{{ID: 2, Account: "private-org", Repositories: []githubapp.Repository{{ID: 3, FullName: "private-org/repo"}}}}}
	aad := g.aad("choices", scope, f.Digest)
	seal, e := g.seal(sel, aad)
	if e != nil {
		t.Fatal(e)
	}
	j, _ := json.Marshal(seal)
	if bytes.Contains(j, []byte("private-org")) {
		t.Fatal("cleartext")
	}
	for _, bad := range [][]byte{g.aad("grant", scope, f.Digest), g.aad("choices", scope, "different"), g.aad("choices", githubapp.LinkScope{Subject: "other", Project: "p", Generation: "g"}, f.Digest)} {
		if _, e := g.open(seal, bad); e == nil {
			t.Fatal("accepted swapped snapshot")
		}
	}
	v, e := g.open(seal, aad)
	if e != nil || v.Installations[0].Repositories[0].FullName != "private-org/repo" {
		t.Fatal(v, e)
	}
}

func TestGitHubProjectRejectsCallbackOverrides(t *testing.T) {
	h := Handler{github: &gitHubLinks{projects: map[string]bool{"p": true}}}
	for _, body := range []string{`{"code":"fixture","state":"invalid","installation_id":10}`, `{"state":"x","repositoryIds":[1],"mayPublish":true}`, `{"state":"x","code":"x","projectId":"p"}`, `{} {}`} {
		w := httptest.NewRecorder()
		h.githubCallback(w, httptest.NewRequest("POST", "/github/callback", strings.NewReader(body)))
		if w.Code != 400 {
			t.Fatal(body, w.Code)
		}
	}
}

func TestRunnerLinkIsolated(t *testing.T) {
	h := Handler{github: &gitHubLinks{projects: map[string]bool{"p": true}}}
	if err := h.ConfigureRunnerLinks(t.Context(), nil, nil, nil, "", ""); err != nil || h.runnerLinks != nil || h.github == nil {
		t.Fatal("defaults changed", err)
	}
	r := chi.NewRouter()
	h.Routes(r)
	for _, tc := range [][3]string{{"GET", "/project/p/github?purpose=runners", ""}, {"POST", "/project/p/github/connect", `{"purpose":"runners","organization":"example"}`}} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(tc[0], tc[1], strings.NewReader(tc[2])))
		if w.Code != 404 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Code)
		}
	}
	h.runnerLinks = &gitHubLinks{projects: map[string]bool{"p": true}}
	if err := h.runnerStep(t.Context(), "other", nil); err != ghOff {
		t.Fatal("other project enabled")
	}
	for _, rc := range []*httpx.RequestContext{nil, {Sub: "user", PAT: true}, {Sub: "user", SigV4KeyID: "key"}, {Sub: "owner", ProjectToken: &httpx.ProjectToken{Level: "full"}}} {
		if e := h.runnerStep(httpx.WithRC(t.Context(), rc), "p", nil); e == nil {
			t.Fatal("accepted non-customer session")
		}
	}
	for _, input := range []string{`{"purpose":"runners","organization":"example","installationId":8}`, `{"purpose":"runners","organization":"example","adminVerified":true}`} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/project/p/github/connect", strings.NewReader(input)))
		if w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
	if _, err := h.resolveRunner(t.Context(), "p", "", runners.Config{}); !errors.Is(err, runners.ErrBlocked) {
		t.Fatal("linking enabled VM admission")
	}
	row := runnerGrant{Revision: "r", LinkedBy: "linker", Generation: "g", Method: runnerProofMethod, GrantedAt: time.Unix(1, 0)}
	k, _ := textcrypt.NewBlobKeys("fixture", map[string]string{"fixture": strings.Repeat("z", 32)})
	kid, blob, err := k.Seal([]byte("proof"), row.aad("p"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		r runnerGrant
		p string
	}{{row, "other-project"}, {func() runnerGrant { x := row; x.Revision = "replacement"; return x }(), "p"}, {func() runnerGrant { x := row; x.Generation = "rotated"; return x }(), "p"}, {func() runnerGrant { x := row; x.Method = "repository-list"; return x }(), "p"}} {
		if _, e := k.Open(kid, blob, tc.r.aad(tc.p)); e == nil {
			t.Fatal("accepted transplanted evidence")
		}
	}
	if _, e := k.Open(kid, blob, (&gitHubLinks{prefix: "github/builds/v1"}).aad("grant", githubapp.LinkScope{Project: "p", Subject: "linker", Generation: "g"}, "")); e == nil {
		t.Fatal("evidence accepted for builds")
	}
}
