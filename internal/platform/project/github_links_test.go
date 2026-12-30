package project

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestGitHubProjectDisabled(t *testing.T) {
	h := &Handler{}
	if err := h.ConfigureGitHubLinks(t.Context(), nil, nil, nil, "", ""); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	h.Routes(r)
	for _, tc := range [][2]string{{"GET", "/project/p/github?purpose=builds"}, {"POST", "/project/p/github/connect"}, {"POST", "/github/callback"}} {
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
	g := gitHubLinks{}
	g.keys, _ = textcrypt.NewBlobKeys("fixture", map[string]string{"fixture": strings.Repeat("x", 32)})
	scope := githubapp.LinkScope{Subject: "s", Project: "p", Generation: "g"}
	sel := githubapp.Selection{UserID: 42, Installations: []githubapp.Installation{{ID: 2, Account: "private-org", Repositories: []githubapp.Repository{{ID: 3, FullName: "private-org/repo"}}}}}
	aad := ghAAD("choices", scope, f.Digest)
	seal, e := g.seal(sel, aad)
	if e != nil {
		t.Fatal(e)
	}
	j, _ := json.Marshal(seal)
	if bytes.Contains(j, []byte("private-org")) {
		t.Fatal("cleartext")
	}
	for _, bad := range [][]byte{ghAAD("grant", scope, f.Digest), ghAAD("choices", scope, "different"), ghAAD("choices", githubapp.LinkScope{Subject: "other", Project: "p", Generation: "g"}, f.Digest)} {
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
