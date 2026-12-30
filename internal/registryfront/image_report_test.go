package registryfront

import (
	"crypto/ed25519"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

// No listener, registry, scanner, credentials, or network: only an in-process handler and synthetic export files.
func TestImageReportFront(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	f, err := New(Config{Host: host, PortalURL: "https://portal.invalid", PassKey: pub, Zot: "http://127.0.0.1:1",
		Storage: t.TempDir(), UploadsPerProject: 1, Log: slog.New(slog.DiscardHandler), ReportDirectory: dir})
	if err != nil {
		t.Fatal(err)
	}
	repo := projA + "/apps/api"
	other := projB + "/apps/api"
	older := "sha256:" + strings.Repeat("1", 64)
	at := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	put := func(repo, key, subject string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, repo), 0o755); err != nil {
			t.Fatal(err)
		}
		b := fmt.Appendf(nil, `{"version":1,"repository":%q,"digest":%q,"reportedAt":%q,"counts":{"critical":0,"high":2,"medium":0,"low":0,"unknown":0},"providerDetail":"fixture-only-private"}`, repo, subject, at)
		if err := os.WriteFile(filepath.Join(dir, repo, ".image-report-"+strings.Replace(key, ":", "-", 1)+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(repo, digest, digest)
	put(other, digest, digest) // identical digest is not authority to read another repository
	put(repo, older, digest)   // exact filename alone is not authority to present mismatched content
	portal := signWith(key, eddsa, claims{"access": grant(repo + ":pull"), "proxcloud": portalClaim("portal", "", "", 0)})
	tenant := signWith(key, eddsa, claims{"access": grant(repo + ":pull"), "proxcloud": portalClaim("user", projA, "", 0)})
	for _, tc := range []struct {
		name, method, repo, digest, token string
		want                              int
	}{
		{"present", "GET", repo, digest, portal, 200},
		{"missing", "GET", repo, "sha256:" + strings.Repeat("2", 64), portal, 404},
		{"wrong subject", "GET", repo, older, portal, 503},
		{"outside portal scope", "GET", other, digest, portal, 401},
		{"registry credential", "GET", repo, digest, tenant, 401},
		{"anonymous", "GET", repo, digest, "", 401},
		{"tag not digest", "GET", repo, "latest", portal, 400},
		{"read only", "POST", repo, digest, portal, 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := url.Values{"repository": {tc.repo}, "digest": {tc.digest}}
			r := httptest.NewRequest(tc.method, registry.ImageReportPath+"?"+q.Encode(), nil)
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			f.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d", w.Code, tc.want)
			}
			if strings.Contains(w.Body.String(), "fixture-only-private") {
				t.Fatal("provider detail was not filtered")
			}
			if tc.want == 200 && (!strings.Contains(w.Body.String(), tc.digest) || !strings.Contains(w.Body.String(), `"high":2`)) {
				t.Fatal("response does not carry exact digest and report counts")
			}
		})
	}
}
