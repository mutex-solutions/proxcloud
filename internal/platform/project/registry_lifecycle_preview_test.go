package project

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type lifecyclePreviewTransport func(*http.Request) (*http.Response, error)

func (f lifecyclePreviewTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRegistryLifecyclePreviewTagVersion(t *testing.T) {
	key, err := x509.MarshalPKCS8PrivateKey(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	es := &externalservice.ExternalService{
		Config: map[string]any{"registry": map[string]any{"host": "registry.invalid"}},
		Secret: map[string]any{"signingKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})), "pullKey": base64.StdEncoding.EncodeToString(make([]byte, 32))},
	}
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
				if req.Method != "HEAD" || req.URL.String() != "https://registry.invalid/v2/"+repo+"/manifests/release" {
					t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				}
				parts := strings.Split(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), ".")
				if len(parts) != 3 {
					return nil, errors.New("missing portal pass")
				}
				b, err := base64.RawURLEncoding.DecodeString(parts[1])
				var c registry.Claims
				if err != nil || json.Unmarshal(b, &c) != nil || c.Portal.Kind != registry.KindPortal || len(c.Access) != 1 || c.Access[0].Name != repo || !slices.Equal(c.Access[0].Actions, []string{"pull"}) {
					t.Error("expected a read-only portal pass for exactly this repository")
				}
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
