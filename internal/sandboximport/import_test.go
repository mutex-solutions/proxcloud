package sandboximport

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

const Registry = "registry.example.test/t"
const template = "0123456789abcdef0123"

var policy = Policy{TemplateRegistry: Registry, SourceRepositories: map[string][]string{"https://registry.example.test": {"migration/app"}, "https://registry.other.test": {"migration/app"}}, AllowAnonymous: true}

const project = "0123456789abcdef01234567"

var hash = "sha256:" + strings.Repeat("a", 64)

func TestSource(t *testing.T) {
	for _, s := range []string{Registry + "/" + project + "/" + template + "@" + hash, "registry.example.test/migration/app@" + hash, "registry.other.test/migration/app@" + hash} {
		if _, e := policy.Source(s, project); e != nil {
			t.Errorf("%s: %v", s, e)
		}
	}
	for _, s := range []string{Registry + "/ffffffffffffffffffffffff/app@" + hash, "https://registry.example.test/migration/app@" + hash, "registry.example.test:444/migration/app@" + hash, "registry.example.test.evil/migration/app@" + hash, "registry.example.test/migration/app:latest", "registry.example.test/migration/app:tag@" + hash, "registry.example.test/migration/../app@" + hash, "registry.example.test/t-evil/x@" + hash, "registry.other.test/t/" + project + "/" + template + "@" + hash} {
		if _, e := policy.Source(s, project); e == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestGuard(t *testing.T) {
	calls := 0
	g := GuardTransport{Repositories: map[string]bool{"registry.example.test/migration/app": true}, Base: rt(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}, nil
	})}
	for _, s := range []string{"http://registry.example.test/v2/", "https://127.0.0.1/v2/", "https://metadata.google.internal/v2/", "https://registry.example.test/service/token?scope=repository:other/repo:pull", "https://registry.other.test/v2/migration/app/manifests/x", "https://registry.other.test/service/token", "https://registry.other.test/v2/", "https://registry.example.test/v2/migration/app/../other/x", "https://registry.example.test/v2/migration/app/%2e%2e/x"} {
		r, _ := http.NewRequest("GET", s, nil)
		if _, e := g.RoundTrip(r); e == nil {
			t.Errorf("allowed %s", s)
		}
	}
	if calls != 0 {
		t.Fatalf("untrusted requests reached network: %d", calls)
	}
	for _, s := range []string{"https://registry.example.test/v2/migration/app/manifests/" + hash, "https://registry.example.test/service/token?scope=repository:migration/app:pull"} {
		r, _ := http.NewRequest("GET", s, nil)
		if _, e := g.RoundTrip(r); e != nil {
			t.Fatal(e)
		}
	}
}
func TestCredentialRepositoryBoundary(t *testing.T) {
	c := Credentials{"registry.example.test/migration/app": {Username: "source", Password: "a"}, Registry + "/" + project + "/" + template: {Username: "push", Password: "b"}}
	for ref, want := range map[string]string{"registry.example.test/migration/app": "source", Registry + "/" + project + "/" + template: "push", Registry + "/other/app": ""} {
		repo, _ := name.NewRepository(ref)
		a, e := c.Resolve(repo)
		if e != nil {
			t.Fatal(e)
		}
		v, _ := a.Authorization()
		if v.Username != want {
			t.Fatalf("%s identity=%s", ref, v.Username)
		}
	}
}

func TestProjectRegistryImport(t *testing.T) {
	const host = "registry.example.test"
	const src = project + "/team/app"
	const dst = "t/" + project + "/" + template
	p := Policy{TemplateRegistry: Registry, ProjectRegistry: true}
	store := registry.New()
	origin := rt(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.Body == nil { // server requests always have a body, even an empty PUT
			r = r.Clone(r.Context())
			r.Body = http.NoBody
		}
		store.ServeHTTP(w, r)
		res := w.Result()
		res.Request = r
		return res, nil
	})
	img := mirrorTestImage(t, "project image")
	tag, _ := name.NewTag(host + "/" + src + ":test")
	index := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{
		Platform: &v1.Platform{OS: "linux", Architecture: "amd64"},
	}})
	if err := remote.WriteIndex(tag, index, remote.WithTransport(origin)); err != nil {
		t.Fatal(err)
	}
	d, _ := img.Digest()
	idx, _ := index.Digest()
	// The front challenges /v2/ without a scope. The client must ask for the exact repository itself.
	scopes := map[string]string{"source": src + ":pull", "push": dst + ":push,pull", "pull": dst + ":pull"}
	var sourceOnly atomic.Bool
	front := rt(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/v2/":
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://registry.example.test/token",service="registry.example.test"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/token":
			u, _, ok := r.BasicAuth()
			q := r.URL.Query()
			if !ok || scopes[u] == "" || (sourceOnly.Load() && u != "source") || q.Get("scope") != "repository:"+scopes[u] || q.Get("service") != host {
				t.Errorf("unexpected token request for %q: %v", u, q)
				w.WriteHeader(http.StatusForbidden)
				break
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"token": u})
		default:
			u := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			repo, _, _ := strings.Cut(scopes[u], ":")
			if repo == "" || !strings.HasPrefix(r.URL.Path, "/v2/"+repo+"/") {
				t.Errorf("unexpected identity %q for %s", u, r.URL.Path)
				w.WriteHeader(http.StatusForbidden)
				break
			}
			if r.URL.Path == "/v2/"+src+"/manifests/"+hash { // otherwise valid bytes under the wrong digest
				r = r.Clone(r.Context())
				r.URL.Path = "/v2/" + src + "/manifests/" + d.String()
			}
			return origin.RoundTrip(r)
		}
		res := w.Result()
		res.Request = r
		return res, nil
	})
	auth := func(user string) authn.AuthConfig { return authn.AuthConfig{Username: user, Password: "fixture"} }
	copyImage := func(digest string) (*Result, error) {
		return run(t.Context(), p, project, host+"/"+src+"@"+digest, host+"/"+dst+":build", auth("source"), auth("push"), auth("pull"), front)
	}
	if got, err := copyImage(d.String()); err != nil || got.Image != host+"/"+dst+"@"+d.String() {
		t.Fatalf("copy: %+v, %v", got, err)
	}
	sourceOnly.Store(true) // neither invalid source may start a push
	for _, invalid := range []string{idx.String(), hash} {
		if _, err := copyImage(invalid); err == nil {
			t.Errorf("accepted an index or wrong digest %q", invalid)
		}
	}
	p.AllowAnonymous = true
	if _, err := run(t.Context(), p, project, host+"/"+src+"@"+d.String(), host+"/"+dst+":build", authn.AuthConfig{}, auth("push"), auth("pull"), front); err == nil || !strings.Contains(err.Error(), "anonymous") {
		t.Errorf("project copy must require a source login: %v", err)
	}
}

// Exercise the actual OCI library against an in-memory registry while retaining production
// URL guards. The rewrite occurs ONLY in this test transport, after guard authorization.
func TestImportRegistryIntegration(t *testing.T) {
	var enforce atomic.Bool
	var public atomic.Bool
	handler := registry.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if enforce.Load() {
			u, _, _ := r.BasicAuth()
			if strings.HasPrefix(r.URL.Path, "/v2/migration/") {
				want := "source"
				if public.Load() {
					want = ""
				}
				if u != want {
					w.WriteHeader(403)
					return
				}
				// Even an anonymous source must never receive a platform robot.
				if public.Load() && r.Header.Get("Authorization") != "" {
					t.Error("anonymous source received authorization")
				}
			}
			if strings.HasPrefix(r.URL.Path, "/v2/t/") {
				want := "pull"
				if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete {
					want = "push"
				}
				if u != want && !(u == "push" && (r.Method == http.MethodGet || r.Method == http.MethodHead)) {
					w.WriteHeader(403)
					return
				}
			}
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	base := rt(func(r *http.Request) (*http.Response, error) {
		copy := r.Clone(r.Context())
		u := *r.URL
		copy.URL = &u
		copy.URL.Scheme = "http"
		copy.URL.Host = strings.TrimPrefix(server.URL, "http://")
		copy.Host = copy.URL.Host
		resp, err := http.DefaultTransport.RoundTrip(copy)
		if resp != nil {
			resp.Request = r // as a real transport answers: the client derives the scheme and Locations from the guarded request
		}
		return resp, err
	})
	srcRepo := "registry.example.test/migration/app"
	dstRepo := Registry + "/" + project + "/" + template
	img, e := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "amd64", Config: v1.Config{User: "app", WorkingDir: "/srv", Env: []string{"HELLO=preserved", "PATH=/bin"}}})
	if e != nil {
		t.Fatal(e)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "data", Mode: 0644, Size: 5})
	_, _ = tw.Write([]byte("hello"))
	_ = tw.Close()
	layer, e := tarball.LayerFromReader(bytes.NewReader(buf.Bytes()))
	if e != nil {
		t.Fatal(e)
	}
	img, e = mutate.AppendLayers(img, layer)
	if e != nil {
		t.Fatal(e)
	}
	srcTag, _ := name.NewTag(srcRepo + ":test")
	if e = remote.Write(srcTag, img, remote.WithTransport(base)); e != nil {
		t.Fatal(e)
	}
	d, _ := img.Digest()
	source := srcRepo + "@" + d.String()
	srcAuth := authn.AuthConfig{Username: "source", Password: "source-only"}
	pushAuth := authn.AuthConfig{Username: "push", Password: "push-only"}
	pullAuth := authn.AuthConfig{Username: "pull", Password: "pull-only"}
	enforce.Store(true)
	if _, err := run(context.Background(), policy, project, source, dstRepo+":build-1", authn.AuthConfig{}, pushAuth, pullAuth, base); err == nil {
		t.Fatal("source permission check bypassed")
	}
	result, e := run(context.Background(), policy, project, source, dstRepo+":build-1", srcAuth, pushAuth, pullAuth, base)
	if e != nil {
		t.Fatal(e)
	}
	public.Store(true)
	// The same OCI transfer works anonymously even though destination push/pull
	// remain authenticated and repository-scoped on the SAME registry host.
	_, e = run(context.Background(), policy, project, source, Registry+"/"+project+"/00000000000000000000:build-1", authn.AuthConfig{}, pushAuth, pullAuth, base)
	if e != nil {
		t.Fatalf("public migration: %v", e)
	}
	if _, err := run(context.Background(), policy, project, source, dstRepo+":build-1", srcAuth, pushAuth, pullAuth, base); err == nil {
		t.Fatal("supplied source auth silently fell back to anonymous")
	}
	enforce.Store(false)
	if e != nil {
		t.Fatal(e)
	}
	if result.User != "app" || result.Workdir != "/srv" || result.DestinationDigest != d.String() {
		t.Fatalf("result=%+v", result)
	}
	dst, _ := name.NewDigest(result.Image)
	out, e := remote.Image(dst, remote.WithTransport(base))
	if e != nil {
		t.Fatal(e)
	}
	cfg, _ := out.ConfigFile()
	b, _ := json.Marshal(cfg.Config.Env)
	if !strings.Contains(string(b), "HELLO=preserved") {
		t.Fatal("image ENV lost")
	}
	result, e = run(context.Background(), policy, project, result.Image, dstRepo, authn.AuthConfig{}, authn.AuthConfig{}, authn.AuthConfig{}, base)
	if e != nil || result.Image != dst.String() {
		t.Fatalf("canonical registration=%+v %v", result, e)
	}
	for _, cfg := range []*v1.ConfigFile{{OS: "linux", Architecture: "arm64"}, {OS: "linux", Architecture: "amd64", Config: v1.Config{User: "1000:1000"}}, {OS: "linux", Architecture: "amd64", Config: v1.Config{Env: []string{"PROXCLOUD_START_CMD=evil"}}}} {
		bad, _ := mutate.ConfigFile(empty.Image, cfg)
		d, _ := bad.Digest()
		if e = remote.Write(srcTag, bad, remote.WithTransport(base)); e != nil {
			t.Fatal(e)
		}
		if _, e = run(context.Background(), policy, project, srcRepo+"@"+d.String(), dstRepo+":build-1", authn.AuthConfig{}, authn.AuthConfig{}, authn.AuthConfig{}, base); e == nil {
			t.Fatalf("accepted unsupported config: %+v", cfg)
		}
	}
}
