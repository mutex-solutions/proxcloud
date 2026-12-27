package sandboximport

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestProjectTokenGuard(t *testing.T) {
	const host = "registry.example.test:5443"
	const repo = project + "/app"
	const query = "?service=" + host + "&scope=repository:" + repo + ":pull"
	calls := 0
	g := GuardTransport{projectRegistryHost: host, Repositories: map[string]bool{host + "/" + repo: true, "other.test/" + repo: true},
		Base: rt(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})}
	for _, path := range []string{
		"other.test/token?service=other.test&scope=repository:" + repo + ":pull",
		host + "/token?service=other.test&scope=repository:" + repo + ":pull",
		host + "/token/" + query, host + "/%74oken" + query, host + "/token" + query + "&extra=%xx",
		host + "/token?service=" + host, host + "/token" + query + "&scope=repository:other/app:pull",
		host + "/token" + query + "&extra=1", host + "/token" + query + ",delete",
		host + "/token?service=" + host + "&scope=repository:" + repo + "/nested:pull"} {
		r, _ := http.NewRequest(http.MethodGet, "https://"+path, nil)
		if _, err := g.RoundTrip(r); err == nil {
			t.Errorf("accepted %s", path)
		}
	}
	r, _ := http.NewRequest(http.MethodGet, "https://"+host+"/token"+query, nil)
	post, _ := http.NewRequest(http.MethodPost, r.URL.String(), nil)
	if _, err := g.RoundTrip(post); err == nil {
		t.Error("accepted a token POST")
	}
	installer := g
	installer.projectRegistryHost = ""
	if _, err := installer.RoundTrip(r); err == nil || calls != 0 {
		t.Fatal("unapproved token request reached the network")
	}
	if _, err := g.RoundTrip(r); err != nil {
		t.Fatal(err)
	}
	for _, resp := range []*http.Response{
		{StatusCode: 307, Header: http.Header{"Location": {"https://" + host + "/v2/"}}, Body: http.NoBody},
		{StatusCode: 200, ContentLength: 2<<20 + 1, Body: http.NoBody},
	} {
		g.Base = rt(func(*http.Request) (*http.Response, error) { return resp, nil })
		if _, err := g.RoundTrip(r); err == nil {
			t.Error("accepted a redirected or oversized token response")
		}
	}
}

func TestGuardRejectsNestedRepositoriesAndUploadLocations(t *testing.T) {
	calls := 0
	g := GuardTransport{Repositories: map[string]bool{"registry.example.test/migration/app": true}, Base: rt(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	for _, path := range []string{
		"/v2/migration/app/other/manifests/" + hash,
		"/v2/migration/app/other/blobs/uploads/u",
		"/v2/migration/app/blobs/uploads/u/other",
		"/v2/migration/app/blobs/uploads/?mount=" + hash + "&from=other/repo",
		"/v2/migration/app/blobs/uploads/u?scope=repository:other/repo:push",
		"/v2/migration/app/tags/list",
		"/service/token?scope=repository:migration/app/other:pull",
	} {
		r, _ := http.NewRequest(http.MethodPut, "https://registry.example.test"+path, nil)
		if _, err := g.RoundTrip(r); err == nil {
			t.Errorf("untrusted endpoint accepted %s", path)
		}
	}
	if calls != 0 {
		t.Fatal("untrusted endpoints reached credential-bearing transport", calls)
	}
	r, _ := http.NewRequest(http.MethodPut, "https://registry.example.test/v2/migration/app/blobs/uploads/uuid-123?_state=opaque&digest="+hash, nil)
	if _, err := g.RoundTrip(r); err != nil {
		t.Fatal("exact upload rejected", err)
	}
}

// Actual ggcr follows a 202 upload Location. A server-selected nested repository
// must fail before it reaches the network, even on the otherwise authorized host.
func TestStreamingPushRejectsMaliciousNested202UploadLocation(t *testing.T) {
	badCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/other/") {
			badCalls++
		}
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(200)
		case r.Method == http.MethodHead:
			w.WriteHeader(404)
		case r.Method == http.MethodPost:
			w.Header().Set("Location", "https://registry.example.test/v2/migration/app/other/blobs/uploads/uuid-1")
			w.WriteHeader(202)
		default:
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	base := rt(func(r *http.Request) (*http.Response, error) {
		c := r.Clone(r.Context())
		u := *r.URL
		c.URL = &u
		c.URL.Scheme = "http"
		c.URL.Host = strings.TrimPrefix(server.URL, "http://")
		resp, err := http.DefaultTransport.RoundTrip(c)
		if resp != nil {
			resp.Request = r // as a real transport answers: the client derives the scheme and Locations from the guarded request
		}
		return resp, err
	})
	g := GuardTransport{Repositories: map[string]bool{"registry.example.test/migration/app": true}, Base: base}
	ref, _ := name.NewTag("registry.example.test/migration/app:test")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := remote.Write(ref, empty.Image, remote.WithContext(ctx), remote.WithTransport(g), remote.WithAuth(authn.FromConfig(authn.AuthConfig{Username: "push", Password: "secret"})))
	if err == nil || badCalls != 0 {
		t.Fatal("nested upload reached network", err, badCalls)
	}
}
