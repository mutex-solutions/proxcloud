package project

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const testBuildSource = `{"linkId":"12","repositoryId":34,"branch":"feature/main","rootDir":"src","autoDeploy":true}`

func buildFixture(t *testing.T) (*Handler, *functionDoc) {
	t.Helper()
	h := &Handler{github: &gitHubLinks{projects: map[string]bool{"p": true}}}
	fn := &functionDoc{ID: "fn-1234567890abcdef", ProjectID: "p", ServiceID: "svc"}
	if err := h.ConfigureFunctionBuilds("p"); err != nil {
		t.Fatal(err)
	}
	s, err := h.sourceRequest(fn, map[string]json.RawMessage{"source": json.RawMessage(testBuildSource)})
	if err != nil {
		t.Fatal(err)
	}
	s.Repository = "org/repo"
	fn.SourceBuild = s
	return h, fn
}
func TestFunctionBuildSourceAvailable(t *testing.T) {
	h, fn := buildFixture(t)
	grant := githubapp.Selection{Installations: []githubapp.Installation{
		{ID: 11},
		{ID: 12, Repositories: []githubapp.Repository{{ID: 34, FullName: "org/repo"}}},
	}}
	if !h.sourceAvailable(fn.ProjectID, grant) || h.sourceAvailable("other", grant) {
		t.Fatal("source availability must be scoped to the opted-in project")
	}
	if h.sourceAvailable(fn.ProjectID, githubapp.Selection{}) {
		t.Fatal("an empty or expired grant must not enable source selection")
	}
	for _, inst := range []githubapp.Installation{
		{ID: 12},
		{Repositories: grant.Installations[1].Repositories},
		{ID: 12, Repositories: []githubapp.Repository{{FullName: "org/repo"}, {ID: 34}}},
	} {
		if h.sourceAvailable(fn.ProjectID, githubapp.Selection{Installations: []githubapp.Installation{inst}}) {
			t.Fatal("incomplete selection enabled source creation")
		}
	}
	if err := h.ConfigureFunctionBuilds(""); err != nil || h.sourceAvailable(fn.ProjectID, grant) {
		t.Fatal("link-only project exposed source selection")
	}
}

func TestFunctionBuildDisabledByDefault(t *testing.T) {
	h := &Handler{github: &gitHubLinks{projects: map[string]bool{"p": true}}}
	if err := h.ConfigureFunctionBuilds("other"); err == nil {
		t.Fatal("accepted project without linking")
	}
	if _, err := h.sourceRequest(&functionDoc{ProjectID: "p"}, map[string]json.RawMessage{"source": json.RawMessage(testBuildSource)}); err == nil {
		t.Fatal("linking enabled source")
	}
	api := chi.NewRouter()
	h.Routes(api)
	for _, verb := range []string{"GET", "POST"} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(verb, "/project/p/functions/fn-1234567890abcdef/builds", nil))
		if w.Code != 404 {
			t.Fatal(verb, w.Code)
		}
	}
	h.SyncFunctionBuilds(t.Context())
}
func TestFunctionBuildChoice(t *testing.T) {
	h, fn := buildFixture(t)
	s := fn.SourceBuild
	if !s.Manual || !s.AutoDeploy || s.Dockerfile != "Dockerfile" || s.Revision == "" || functionStatus(fn, 0) != "BUILDING" {
		t.Fatal(s)
	}
	for _, field := range []string{"registryAuth", "image", "imageFollow"} {
		if _, err := h.sourceRequest(fn, map[string]json.RawMessage{field: json.RawMessage("null")}); err == nil {
			t.Error(field)
		}
	}
	for _, raw := range []string{`null`, `{"branch":"main"}`, strings.Replace(testBuildSource, "src", "../app", 1), strings.Replace(testBuildSource, "feature/main", ".hidden/main", 1), strings.Replace(testBuildSource, "feature/main", "tag..branch", 1), strings.Replace(testBuildSource, "true", `false,"autoDeploy":true`, 1), strings.Replace(testBuildSource, "true", `true,"repository":"other"`, 1), strings.Replace(testBuildSource, "true", `true,"dockerfile":"/Dockerfile"`, 1)} {
		if _, err := h.sourceRequest(fn, map[string]json.RawMessage{"source": json.RawMessage(raw)}); err == nil {
			t.Error(raw)
		}
	}
	if next, err := h.sourceRequest(fn, map[string]json.RawMessage{"source": json.RawMessage(`null`), "image": json.RawMessage(`"image"`)}); err != nil || next != nil {
		t.Fatal(next, err)
	}
	sel := githubapp.Selection{Installations: []githubapp.Installation{{ID: 12, Repositories: []githubapp.Repository{{ID: 34, FullName: "org/repo"}}}}}
	if _, _, ok := s.selection(sel); !ok {
		t.Fatal("selected repository refused")
	}
	sel.Installations[0].ID = 100
	if _, _, ok := s.selection(sel); ok {
		t.Fatal("installation mismatch")
	}
	sel.Installations[0].ID = 12
	sel.Installations[0].Repositories[0].FullName = "new-owner/repo"
	if _, _, ok := s.selection(sel); ok {
		t.Fatal("renamed repository")
	}
}

const testBuildpacksSource = `{"linkId":"12","repositoryId":34,"branch":"main","buildMethod":"buildpacks","autoDeploy":false}`

func TestFunctionBuildSourceMethod(t *testing.T) {
	h, fn := buildFixture(t)
	parse := func(raw string) (*buildSource, error) {
		return h.sourceRequest(fn, map[string]json.RawMessage{"source": json.RawMessage(raw)})
	}
	for _, raw := range []string{testBuildSource, strings.TrimSuffix(testBuildSource, "}") + `,"dockerfile":""}`} {
		if next, err := parse(raw); err != nil || next.BuildMethod != "" || next.Dockerfile != "Dockerfile" {
			t.Fatalf("legacy source %s: %v %v", raw, next, err)
		}
	}
	if next, err := parse(testBuildpacksSource); err != nil || next.BuildMethod != sandbox.FunctionBuildpacksMethod || next.Dockerfile != "" || !next.Manual || next.AutoDeploy {
		t.Fatalf("buildpacks source: %v %v", next, err)
	}
	for _, method := range []string{`null`, `""`, `"dockerfile"`, `"Buildpacks"`, `false`, `[]`, `"buildpacks","buildMethod":"buildpacks"`, `"buildpacks","dockerfile":""`, `"buildpacks","dockerfile":"Dockerfile"`, `"buildpacks","extra":false`, `"buildpacks","rootDir":null`} {
		if _, err := parse(strings.Replace(testBuildpacksSource, `"buildpacks"`, method, 1)); err == nil {
			t.Errorf("accepted build method fields: %s", method)
		}
	}
	for _, field := range []string{"image", "imageFollow", "registryAuth"} {
		if _, err := h.sourceRequest(fn, map[string]json.RawMessage{"source": json.RawMessage(testBuildpacksSource), field: json.RawMessage(`null`)}); err == nil {
			t.Errorf("accepted Buildpacks alongside %s", field)
		}
	}
}

func TestFunctionBuildFirstImageSettings(t *testing.T) {
	s := function.Spec{Name: "hello"}
	cfg := sandbox.FunctionsConfig{}
	if err := s.ValidateBeforeBuild(cfg); err != nil || s.Port != 8080 || s.Image != "" {
		t.Fatal(s, err)
	}
	if s.Validate(cfg) == nil {
		t.Fatal("ordinary validation allowed empty image")
	}
	s.Port = -1
	if s.ValidateBeforeBuild(cfg) == nil {
		t.Fatal("bad settings accepted")
	}
}
func TestFunctionBuildPollFrozenAndRestart(t *testing.T) {
	_, fn := buildFixture(t)
	s := fn.SourceBuild
	now := time.Unix(100, 0).UTC()
	sha := strings.Repeat("a", 40)
	before := *s
	b, ok := s.applyHead(fn, before, sha, "validator", nil, now)
	if !ok || b == nil || b.Commit != sha || b.ID != s.BuildID || b.State != functionBuildQueued || b.Trigger != "manual" || b.Revision != before.Revision || b.Repository != "org/repo" || s.NextPoll != 130 {
		t.Fatal(b, s)
	}
	body, id, err := pgdoc.Marshal(fn)
	if err != nil {
		t.Fatal(err)
	}
	var stored functionDoc
	if err := pgdoc.Unmarshal(body, id, &stored); err != nil || stored.SourceBuild == nil || *stored.SourceBuild != *s {
		t.Fatal(err, string(body))
	}
	raw, _ := json.Marshal((&fnCaller{}).view(&stored, 0))
	text := string(raw)
	if !strings.Contains(text, `"source":{`) || strings.Contains(text, "validator") || strings.Contains(text, "revision") || strings.Contains(text, "sourceBuild") {
		t.Fatal(text)
	}
	var saved buildRecord
	body, id, err = pgdoc.Marshal(b)
	if err != nil || pgdoc.Unmarshal(body, id, &saved) != nil || !reflect.DeepEqual(saved, *b) {
		t.Fatal(string(body), err)
	}
	if _, ok := s.applyHead(fn, before, strings.Repeat("b", 40), "", nil, now); ok {
		t.Fatal("stale response")
	}
	for _, next := range []string{"", sha} {
		if again, ok := s.applyHead(fn, *s, next, "validator", nil, now); !ok || again != nil || s.BuildID != b.ID {
			t.Fatal("unchanged head requeued")
		}
	}
	next, ok := s.applyHead(fn, *s, strings.Repeat("b", 40), "v2", nil, now)
	if !ok || next == nil || next.Trigger != "push" || next.ID == b.ID || b.Commit != sha {
		t.Fatal(next)
	}
	old := *s
	s.reset(true)
	if _, ok := s.applyHead(fn, old, sha, "", nil, now); ok || s.BuildID != "" || !s.Paused || s.Revision == old.Revision {
		t.Fatal("rollback reused observation")
	}
}
func TestFunctionBuildPollRetryAndOneShot(t *testing.T) {
	_, fn := buildFixture(t)
	s := fn.SourceBuild
	s.AutoDeploy = false
	now := time.Unix(100, 0).UTC()
	sha := strings.Repeat("a", 40)
	b, ok := s.applyHead(fn, *s, "", "", &githubapp.StatusError{Status: 429, RetryAfter: 2 * time.Hour}, now)
	if !ok || b != nil || !s.Manual || s.NextPoll != 7300 || s.SourceError == "" {
		t.Fatal(s)
	}
	b, ok = s.applyHead(fn, *s, sha, "", nil, now)
	if !ok || b == nil || s.Manual || s.Failures != 0 {
		t.Fatal(s)
	}
	if _, ok := s.applyHead(fn, *s, strings.Repeat("b", 40), "", nil, now); ok {
		t.Fatal("one-shot kept polling")
	}
	s.reset(false)
	s.applyHead(fn, *s, "", "", githubapp.ErrRepository, now)
	if !s.Paused || s.Manual || s.SourceError == "" {
		t.Fatal(s)
	}
}
