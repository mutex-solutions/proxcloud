package project

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type lifecyclePreviewTransport func(*http.Request) (*http.Response, error)

func (f lifecyclePreviewTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func lifecyclePreviewService(t *testing.T) *externalservice.ExternalService {
	t.Helper()
	key, err := x509.MarshalPKCS8PrivateKey(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	return &externalservice.ExternalService{
		Config: map[string]any{"registry": map[string]any{"host": "registry.invalid"}},
		Secret: map[string]any{"signingKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})), "pullKey": base64.StdEncoding.EncodeToString(make([]byte, 32))},
	}
}

// checkLifecyclePreviewHead pins the registry contract of a preview read: one
// HEAD of a visible tag in the local registry, with a pull-only portal pass
// for exactly that repository and nothing else.
func checkLifecyclePreviewHead(t *testing.T, req *http.Request, repo, tag string) {
	t.Helper()
	wantURL := "https://registry.invalid/v2/" + repo + "/manifests/" + tag
	if req.Method != http.MethodHead || req.URL.String() != wantURL {
		t.Errorf("unexpected request: %s %s, want HEAD %s", req.Method, req.URL, wantURL)
	}
	parts := strings.Split(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		t.Errorf("missing portal pass for %s:%s", repo, tag)
		return
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	var c registry.Claims
	if err != nil || json.Unmarshal(b, &c) != nil {
		t.Errorf("bad portal pass for %s:%s: %v", repo, tag, err)
		return
	}
	if c.Issuer != registry.Issuer || c.Subject != registry.KindPortal || c.Audience != "registry.invalid" ||
		c.Portal.Kind != registry.KindPortal || len(c.Access) != 1 || c.Access[0].Type != "repository" ||
		c.Access[0].Name != repo || !slices.Equal(c.Access[0].Actions, []string{"pull"}) {
		t.Errorf("expected a read-only portal pass for exactly %q", repo)
	}
}

func TestRegistryLifecyclePreviewTagVersion(t *testing.T) {
	es := lifecyclePreviewService(t)
	// The tag still has its old push date and digest in the last poll. A
	// different tag on either side of the page must not cause extra reads.
	const repo = "p/mirror/ghcr.io/team/app"
	s := lifeSnapshot(lifeTag("first", 2*lifeDay), lifeTag("release", 3*lifeDay), lifeTag("last", 4*lifeDay))
	r := s.repositories[lifeRepo]
	r.mirrorID, r.mirrorReady = "ghcr.io", true
	s.repositories = map[string]lifecycleRepository{repo: r}
	doc := registryLifecycle{Mirrors: map[string]lifecyclePolicy{r.mirrorID: {Rules: []lifecycleRule{{Tags: "*", OlderThanDays: new(1)}}}}}
	plan := lifePlan(t, doc, s)
	if len(plan.remove) != 3 {
		t.Fatal(plan)
	}
	for _, tc := range []struct {
		name   string
		status int
		digest string
		want   int
	}{
		{"unchanged", 200, lifeDigest, 0},
		{"same tag new digest", 200, lifePart, 409},
		{"removed", 404, "", 409},
		{"no digest", 200, "", 503},
		{"unavailable", 503, "", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := &Handler{regHTTP: &http.Client{Transport: lifecyclePreviewTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				checkLifecyclePreviewHead(t, req, repo, "release")
				hdr := make(http.Header)
				hdr.Set("Docker-Content-Digest", tc.digest)
				return &http.Response{StatusCode: tc.status, Header: hdr, Body: http.NoBody}, nil
			})}}
			lines, err := h.lifecyclePreviewPage(t.Context(), es, "p", plan, paging.Params{Offset: 1, Limit: 1})
			var he *httpx.HTTPError
			if tc.want != 0 {
				if !errors.As(err, &he) || he.Status != tc.want || len(lines) != 0 {
					t.Errorf("got lines=%v err=%v, want no page and %d", lines, err, tc.want)
				}
			} else if err != nil || len(lines) != 1 || lines[0].Tag != "release" || lines[0].Digest != lifeDigest {
				t.Errorf("lines=%v err=%v", lines, err)
			}
			if calls != 1 {
				t.Errorf("sent %d requests, want just the visible candidate", calls)
			}
		})
	}
}

type lifecyclePreviewCandidate struct {
	repo, name, digest string
	age                time.Duration
}

const (
	lifecyclePreviewOrdinaryRepo = "p/dev/team/tool.v2"
	lifecyclePreviewMirrorRepo   = "p/mirror/ghcr.io/team/app"
)

func lifecyclePreviewDigest(ch byte) string { return "sha256:" + strings.Repeat(string(ch), 64) }

func lifecyclePreviewTag(name, digest string, age time.Duration) lifecycleTag {
	return lifecycleTag{registryTag: registryTag{name, digest}, pushedAt: lifeNow.Add(-age)}
}

func lifecyclePreviewTwoRepoCandidates() []lifecyclePreviewCandidate {
	return []lifecyclePreviewCandidate{
		{lifecyclePreviewOrdinaryRepo, "first", lifecyclePreviewDigest('1'), 2 * lifeDay},
		{lifecyclePreviewOrdinaryRepo, "release", lifecyclePreviewDigest('2'), 3 * lifeDay},
		{lifecyclePreviewOrdinaryRepo, "last", lifecyclePreviewDigest('3'), 4 * lifeDay},
		{lifecyclePreviewMirrorRepo, "beta", lifecyclePreviewDigest('4'), 2 * lifeDay},
		{lifecyclePreviewMirrorRepo, "stable", lifecyclePreviewDigest('5'), 3 * lifeDay},
		{lifecyclePreviewMirrorRepo, "old", lifecyclePreviewDigest('6'), 4 * lifeDay},
	}
}

func lifecyclePreviewTwoRepoPlan(t *testing.T) lifecyclePlan {
	t.Helper()
	old := lifecycleRule{Tags: "*", OlderThanDays: new(1)}
	doc := registryLifecycle{
		Policies: []lifecyclePolicy{{Repositories: "*", Rules: []lifecycleRule{old}}},
		Mirrors:  map[string]lifecyclePolicy{"ghcr.io": {Rules: []lifecycleRule{old}}},
	}
	candidates := lifecyclePreviewTwoRepoCandidates()
	repos := map[string]lifecycleRepository{}
	for _, c := range candidates {
		r := repos[c.repo]
		if r.images == nil {
			r.images = map[string]registryImage{}
		}
		if r.pulls == nil {
			r.pulls = map[string]time.Time{}
		}
		r.tags = append(r.tags, lifecyclePreviewTag(c.name, c.digest, c.age))
		r.images[c.digest] = registryImage{digests: []string{c.digest}}
		if c.repo == lifecyclePreviewMirrorRepo {
			r.mirrorID, r.mirrorReady = "ghcr.io", true
		}
		repos[c.repo] = r
	}
	// Other projects and the platform function tree are not removal candidates
	// and must not be read by a preview.
	repos["other/team/app"] = lifecycleRepository{tags: []lifecycleTag{lifecyclePreviewTag("foreign", lifeDigest, 9*lifeDay)}}
	repos["p/functions/build"] = lifecycleRepository{tags: []lifecycleTag{lifecyclePreviewTag("build", lifeDigest, 9*lifeDay)}}
	s := lifecycleSnapshot{
		project: &Project{ID: "p", Status: StatusEnabled}, now: lifeNow, historySince: lifeNow.Add(-90 * lifeDay),
		repositories: repos,
	}
	plan := lifePlan(t, doc, s)
	if len(plan.remove) != len(candidates) {
		t.Fatalf("got %d removals, want %d: %+v", len(plan.remove), len(candidates), plan.remove)
	}
	for i, c := range candidates {
		l := plan.remove[i]
		if l.repository != c.repo || l.name != c.name || l.digest != c.digest {
			t.Fatalf("removal %d = %s:%s@%s, want %s:%s@%s", i, l.repository, l.name, l.digest, c.repo, c.name, c.digest)
		}
	}
	return plan
}

func TestRegistryLifecyclePreviewMultipleRepositories(t *testing.T) {
	es := lifecyclePreviewService(t)
	plan := lifecyclePreviewTwoRepoPlan(t)
	candidates := lifecyclePreviewTwoRepoCandidates()
	// Skip the first candidate of the ordinary repository: the page spans both
	// repositories, with two tags from one and three from the other.
	visible := candidates[1:]
	wantDigest := map[string]string{}
	wantTags := map[string][]string{}
	for _, c := range visible {
		wantDigest[c.repo+"\x00"+c.name] = c.digest
		wantTags[c.repo] = append(wantTags[c.repo], c.name)
	}

	// Each repository's responses are released in reverse order: the last
	// visible tag answers first, then the ones before it. A preview must still
	// keep every digest with its own tag and page order.
	type gate struct {
		arrived int
		all     chan struct{}
		turn    []chan struct{}
	}
	gates := map[string]*gate{}
	for repo, tags := range wantTags {
		g := &gate{all: make(chan struct{}), turn: make([]chan struct{}, len(tags))}
		for i := range g.turn {
			g.turn[i] = make(chan struct{})
		}
		gates[repo] = g
	}
	var mu sync.Mutex
	calls := map[string]int{}
	total := 0
	h := &Handler{regHTTP: &http.Client{Transport: lifecyclePreviewTransport(func(req *http.Request) (*http.Response, error) {
		path, ok := strings.CutPrefix(req.URL.Path, "/v2/")
		repo, tag, ok2 := strings.Cut(path, "/manifests/")
		if !ok || !ok2 {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL)
			return nil, errors.New("unexpected request path")
		}
		checkLifecyclePreviewHead(t, req, repo, tag)
		mu.Lock()
		total++
		calls[repo+"\x00"+tag]++
		g := gates[repo]
		pos := slices.Index(wantTags[repo], tag)
		if g == nil || pos < 0 || wantDigest[repo+"\x00"+tag] == "" {
			mu.Unlock()
			t.Errorf("unexpected visible tag: %s:%s", repo, tag)
			return nil, errors.New("unexpected visible tag")
		}
		if calls[repo+"\x00"+tag] != 1 {
			mu.Unlock()
			return nil, errors.New("duplicate preview request")
		}
		g.arrived++
		if g.arrived == len(wantTags[repo]) {
			close(g.all)
		}
		mu.Unlock()

		select {
		case <-g.all:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		if pos < len(wantTags[repo])-1 {
			select {
			case <-g.turn[pos]:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		if pos > 0 {
			close(g.turn[pos-1])
		}
		hdr := make(http.Header)
		hdr.Set("Docker-Content-Digest", wantDigest[repo+"\x00"+tag])
		return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: http.NoBody}, nil
	})}}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lines, err := h.lifecyclePreviewPage(ctx, es, "p", plan, paging.Params{Offset: 1, Limit: 5})
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	if len(lines) != len(visible) {
		t.Fatalf("got %d lines, want %d: %v", len(lines), len(visible), lines)
	}
	for i, c := range visible {
		line := lines[i]
		wantRepo := strings.TrimPrefix(c.repo, "p/")
		if line.Repository != wantRepo || line.Tag != c.name || line.Digest != c.digest || !line.PushedAt.Equal(lifeNow.Add(-c.age)) {
			t.Errorf("line %d = %+v, want repository %q tag %q digest %q pushedAt %s", i, line, wantRepo, c.name, c.digest, lifeNow.Add(-c.age))
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if total != len(visible) {
		t.Errorf("sent %d requests, want one per visible candidate (%d)", total, len(visible))
	}
	for _, c := range visible {
		if n := calls[c.repo+"\x00"+c.name]; n != 1 {
			t.Errorf("%s:%s read %d times, want once", c.repo, c.name, n)
		}
	}
}

func TestRegistryLifecyclePreviewStalePage(t *testing.T) {
	es := lifecyclePreviewService(t)
	plan := lifecyclePreviewTwoRepoPlan(t)
	candidates := lifecyclePreviewTwoRepoCandidates()
	// The page spans both repositories: two tags from the ordinary one, then
	// two from the mirror. The last repository tag and the first plan tag are
	// outside the page.
	visible := candidates[1:5]
	wantDigest := map[string]string{}
	for _, c := range visible {
		wantDigest[c.repo+"\x00"+c.name] = c.digest
	}
	for _, tc := range []struct {
		name        string
		staleRepo   string
		staleTag    string
		wantRequest []lifecyclePreviewCandidate
	}{
		{"disappeared in second repository", lifecyclePreviewMirrorRepo, "stable", visible},
		{"disappeared in first repository", lifecyclePreviewOrdinaryRepo, "last", visible[:2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := map[string]int{}
			total := 0
			h := &Handler{regHTTP: &http.Client{Transport: lifecyclePreviewTransport(func(req *http.Request) (*http.Response, error) {
				path, ok := strings.CutPrefix(req.URL.Path, "/v2/")
				repo, tag, ok2 := strings.Cut(path, "/manifests/")
				if !ok || !ok2 {
					t.Errorf("unexpected request: %s %s", req.Method, req.URL)
					return nil, errors.New("unexpected request path")
				}
				checkLifecyclePreviewHead(t, req, repo, tag)
				mu.Lock()
				total++
				calls[repo+"\x00"+tag]++
				mu.Unlock()
				digest, ok := wantDigest[repo+"\x00"+tag]
				if !ok {
					t.Errorf("read a tag outside the page: %s:%s", repo, tag)
				}
				hdr := make(http.Header)
				if repo == tc.staleRepo && tag == tc.staleTag {
					return &http.Response{StatusCode: http.StatusNotFound, Header: hdr, Body: http.NoBody}, nil
				}
				hdr.Set("Docker-Content-Digest", digest)
				return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: http.NoBody}, nil
			})}}

			lines, err := h.lifecyclePreviewPage(t.Context(), es, "p", plan, paging.Params{Offset: 1, Limit: 4})
			var he *httpx.HTTPError
			if !errors.As(err, &he) || he.Status != http.StatusConflict {
				t.Errorf("got err=%v, want a 409 conflict", err)
			}
			if len(lines) != 0 {
				t.Errorf("stale page returned partial lines: %v", lines)
			}
			mu.Lock()
			defer mu.Unlock()
			if total != len(tc.wantRequest) {
				t.Errorf("sent %d requests, want %d", total, len(tc.wantRequest))
			}
			for _, c := range tc.wantRequest {
				if n := calls[c.repo+"\x00"+c.name]; n != 1 {
					t.Errorf("%s:%s read %d times, want once", c.repo, c.name, n)
				}
			}
		})
	}
}
