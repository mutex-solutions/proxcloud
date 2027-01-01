package server

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/mutex-solutions/proxcloud/internal/health"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestManualMaintenanceWritesNeedOperator(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keys := &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}
	realm := func(name string) auth.Realm {
		return auth.Realm{Name: name, IssuerURI: name, ClientID: "console",
			Verifier: oidc.NewVerifier(name, keys, &oidc.Config{ClientID: "console"})}
	}
	a := auth.New(slog.Default())
	a.SetRealms([]auth.Realm{realm("main"), realm("admin")})
	h := admin.NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "admin", "console")
	for _, name := range []string{"run-project-deletion", "run-network-peerings"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			mux := MgmtRouter(health.New(), map[string]http.HandlerFunc{
				name: func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusNoContent) },
			}, nil, a, h)
			for issuer, want := range map[string]int{"": http.StatusUnauthorized, "main": http.StatusForbidden, "admin": http.StatusNoContent} {
				r := httptest.NewRequest(http.MethodPost, "/debug/"+name, nil)
				if issuer != "" {
					r.Header.Set("Authorization", "Bearer "+signedToken(t, key, issuer, "console", "console"))
				}
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				if w.Code != want {
					t.Errorf("%s: status %d, want %d", issuer, w.Code, want)
				}
			}
			if calls != 1 {
				t.Fatalf("ran %d sweeps, want only the operator's", calls)
			}
		})
	}
}

// An authenticated caller reads the API level on the answer of the real router; the same request without a
// credential, and one whose credential the authenticator refuses, get no such header.
func TestAPILevelOnlyForAuthenticatedCallers(t *testing.T) {
	a := auth.New(slog.Default())
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	known := "pct_" + strings.Repeat("a", 40)
	a.SetProjectTokenLookup(func(_ context.Context, digest string) (string, httpx.ProjectToken, func(), error) {
		if digest != auth.HashClientKeySecret(known) {
			return "", httpx.ProjectToken{}, nil, nil
		}
		return "owner", httpx.ProjectToken{ProjectID: "x1", Level: "read", Credential: digest}, nil, nil
	})
	router := appRouter(a, mcp.New(slog.Default(), nil, "customer", "customer", ""))
	for _, tc := range []struct {
		name, bearer string
		status       int
		level        string
	}{
		{"project token", known, http.StatusOK, "13"},
		{"no credential", "", http.StatusUnauthorized, ""},
		{"unknown token", "pct_" + strings.Repeat("b", 40), http.StatusUnauthorized, ""},
	} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if tc.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+tc.bearer)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if got := w.Header().Get(apiLevelHeader); w.Code != tc.status || got != tc.level {
			t.Errorf("%s: status %d, %s %q; want %d, %q", tc.name, w.Code, apiLevelHeader, got, tc.status, tc.level)
		}
	}
}

func TestRequestLoggerHidesMisplacedProjectBearer(t *testing.T) {
	bearer := "pct_" + strings.Repeat("a", 40)
	for _, path := range []string{
		"/api/v1/project/p/service-accounts/sa/access-tokens/" + bearer,
		"/api/v1/project/p/access-tokens/" + bearer,
		"/wrong/path/Bearer%20%70ct_" + bearer[4:] + "/extra",
	} {
		var log bytes.Buffer
		h := requestLogger(slog.New(slog.NewJSONHandler(&log, nil)))(http.NotFoundHandler())
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, path, nil))
		if strings.Contains(log.String(), bearer[4:]) || !strings.Contains(log.String(), "REDACTED") {
			t.Error("request log did not redact a project bearer")
		}
	}
}

func TestVaultRouteLogLabel(t *testing.T) {
	var log bytes.Buffer
	h := requestLogger(slog.New(slog.NewJSONHandler(&log, nil)))(http.NotFoundHandler())
	for _, suffix := range []string{"", "/keys/private-label/encrypt", "/unmatched/private-label", "/versions?path=private-label"} {
		r := httptest.NewRequest("POST", "/api/v1/project/private-id/vault"+suffix, strings.NewReader("private-body"))
		r.Header.Set("Authorization", "Bearer private-header")
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	if strings.Contains(log.String(), "private-") || strings.Contains(log.String(), "reqid") || strings.Contains(log.String(), "bytes") || strings.Count(log.String(), `"path":"/vault"`) != 4 {
		t.Error("Vault access logs must use a fixed route label")
	}
}

func TestAccessLogRedactsPathTokens(t *testing.T) {
	for in, want := range map[string]string{
		"/api/v1/nocloud/abc123/user-data":              "/api/v1/nocloud/REDACTED/user-data",
		"/api/v1/download/abc123":                       "/api/v1/download/REDACTED",
		"/api/v1/metal/iso/abc123.iso":                  "/api/v1/metal/iso/REDACTED",
		"/api/v1/metal/installed/abc123":                "/api/v1/metal/installed/REDACTED",
		"/api/v1/console/abc123/websockify":             "/api/v1/console/REDACTED/websockify",
		"/api/v1/project-invites/abc123":                "/api/v1/project-invites/REDACTED",
		"/api/v1/project-invites/accept/abc123":         "/api/v1/project-invites/accept/REDACTED",
		"/api/v1/project-invites/decline/abc123":        "/api/v1/project-invites/decline/REDACTED",
		"/api/v1/organization-invites/abc123":           "/api/v1/organization-invites/REDACTED",
		"/api/v1/organization-invites/accept/abc123":    "/api/v1/organization-invites/accept/REDACTED",
		"/api/v1/project/6aee58/cloud/6aee59/action":    "/api/v1/project/6aee58/cloud/6aee59/action",
		"/api/v1/project/6aee58/cloud/creates/key/part": "/api/v1/project/6aee58/cloud/creates/REDACTED",
		"/api/v1/bill/6aee58/download/6aee59/receipt":   "/api/v1/bill/6aee58/download/REDACTED/receipt",
	} {
		if got := redactPath(in); got != want {
			t.Errorf("%s = %s, want %s", in, got, want)
		}
	}
}
