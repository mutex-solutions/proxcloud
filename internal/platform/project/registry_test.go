package project

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// The port of HTTPS names the same registry whether it is written or not. Any other port is another registry.
func TestRegistryReference(t *testing.T) {
	const digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	for _, c := range []struct {
		host, image string
		want        registryNeed
		ok          bool
	}{
		{"registry.example.org", "registry.example.org/p/app:v1", registryNeed{repository: "p/app", tag: "v1"}, true},
		{"registry.example.org", "Registry.example.org:443/p/app", registryNeed{repository: "p/app", tag: "latest"}, true},
		{"registry.example.org:443", "registry.example.org/p/app:v1@" + digest, registryNeed{repository: "p/app", digest: digest}, true},
		{"registry.example.org:443", "registry.example.org:443/p/app@" + digest, registryNeed{repository: "p/app", digest: digest}, true},
		{"registry.example.org:8443", "registry.example.org:8443/p/app:v1", registryNeed{repository: "p/app", tag: "v1"}, true},
		{"registry.example.org", "registry.example.org:8443/p/app:v1", registryNeed{}, false},
		{"registry.example.org:8443", "registry.example.org/p/app:v1", registryNeed{}, false},
		{"registry.example.org:8443", "registry.example.org:443/p/app:v1", registryNeed{}, false},
		{"registry.example.org", "docker.io/p/app:v1", registryNeed{}, false},
	} {
		if got, ok := registryReference(c.host, c.image); ok != c.ok || ok && got != c.want {
			t.Errorf("%s in %s: %+v %v, want %+v %v", c.image, c.host, got, ok, c.want, c.ok)
		}
	}
}

func TestRegistryLastPullOfIndex(t *testing.T) {
	latest := time.Unix(100, 0)
	tag := registryTag{"v1", "index"}
	dates := registryDates{
		tags:  map[registryTag]registryTagDates{tag: {PushedAt: &latest}},
		pulls: map[string]time.Time{"index": time.Unix(90, 0), "a": latest, "b": time.Unix(80, 0)},
	}
	if got := dates.of(registryTag{"v1", "a"}, registryImage{digests: []string{"a"}}); got.PushedAt != nil || got.LastPulledAt != nil {
		t.Fatalf("a tag moved to another image before the next poll: %+v", got)
	}
	im := registryImage{digests: []string{"index", "a", "b"}}
	if got := dates.of(tag, im).LastPulledAt; got == nil || !got.Equal(latest) {
		t.Fatalf("last pull: %v, want the newest among all parts", got)
	}
	im.partial = true
	if got := dates.of(tag, im).LastPulledAt; got != nil {
		t.Fatalf("last pull: %v, a part outside the limit may have a later pull", got)
	}
}

func TestRegistryListingSharesCatalogByRegistry(t *testing.T) {
	var pages atomic.Int32
	first := []string{"p/image", "p-other/image"}
	for i := range 998 {
		first = append(first, fmt.Sprintf("other/image-%04d", i))
	}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages.Add(1)
		if r.URL.Path != "/v2/_catalog" || r.Header.Get("Authorization") == "" {
			t.Error("expected a signed catalog request")
		}
		names := first
		if r.URL.Query().Get("last") != "" {
			names = []string{"p/second"}
		}
		_ = json.NewEncoder(w).Encode(map[string][]string{"repositories": names})
	}))
	defer up.Close()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	es := &externalservice.ExternalService{ID: "registry", Config: map[string]any{
		"provider": "registry", "registry": map[string]any{"host": strings.TrimPrefix(up.URL, "https://")},
	}, Secret: map[string]any{
		"signingKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"pullKey":    base64.StdEncoding.EncodeToString(make([]byte, 32)),
	}}
	h := &Handler{regHTTP: up.Client()}
	for project, want := range map[string][]string{"p": {"image", "second"}, "p-other": {"image"}} {
		got, err := h.listedRepositories(t.Context(), es, project)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("listing %s: %v, %v", project, got, err)
		}
	}
	if n := pages.Load(); n != 2 {
		t.Errorf("two listings fetched %d upstream pages; want one walk of two pages", n)
	}
	if got, err := h.projectRepositories(t.Context(), es, "p"); err != nil || !slices.Equal(got, []string{"p/image", "p/second"}) || pages.Load() != 4 {
		t.Errorf("fresh read: %v, %v, %d upstream pages", got, err, pages.Load())
	}
}

// A walk that takes longer than a pass holds ends: the digests of many tags (the console's list, the daily inventory, the
// removal of a mirror) and the parts of one image (the life cycle rules). The clock is the bubble's.
func TestRegistryWalksOutliveAPass(t *testing.T) {
	es := lifecyclePreviewService(t)
	digest := func(i int) string { return fmt.Sprintf("sha256:%064x", i) }
	synctest.Test(t, func(t *testing.T) {
		h := &Handler{regHTTP: &http.Client{Transport: reportRoundTrip(func(r *http.Request) (*http.Response, error) {
			time.Sleep(5 * time.Second)
			var pass registry.Claims
			raw, err := base64.RawURLEncoding.DecodeString(strings.Split(r.Header.Get("Authorization"), ".")[1])
			if err != nil || json.Unmarshal(raw, &pass) != nil {
				t.Error("no pass")
			}
			res := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Docker-Content-Digest": {digest(1)}}, Body: http.NoBody}
			switch {
			case time.Now().Unix() >= pass.Expires:
				res.StatusCode = http.StatusUnauthorized
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, digest(0)):
				var parts []string
				for i := range registryMaxParts {
					parts = append(parts, fmt.Sprintf(`{"digest":%q}`, digest(i+1)))
				}
				res.Body = io.NopCloser(strings.NewReader(`{"manifests":[` + strings.Join(parts, ",") + `]}`))
			case r.Method == http.MethodGet:
				res.Body = io.NopCloser(strings.NewReader(`{}`))
			}
			return res, nil
		})}}
		reg, _, err := h.registryClient(es, registryAccess("p/app", "pull"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reg.manifestDigests(t.Context(), "p/app", make([]string, 1000)); err != nil {
			t.Errorf("many tags: %v", err)
		}
		repo := lifecycleRepository{images: map[string]registryImage{}}
		if err := h.readLifecycleImages(t.Context(), es, "p/app", repo, []string{digest(0)}); err != nil || len(repo.images[digest(0)].digests) != registryMaxParts+1 {
			t.Errorf("an image of many parts: %v", err)
		}
	})
}
