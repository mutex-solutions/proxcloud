package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
)

// TestNoCredentialProtectedRoutesAnd404 sends every route of the real app router without a credential: each one
// that is not public answers 401 with the bearer challenge, so none reaches its handler. A path no route serves
// answers 404 with the envelope, as it does with a credential, so a client probing for a discovery document is told
// it is not here instead of being asked to sign in.
func TestNoCredentialProtectedRoutesAnd404(t *testing.T) {
	h := appRouter(&auth.Authenticator{}, mcp.New(slog.Default(), nil, "", "", ""))
	send := func(method, target, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	challenged := func(w *httptest.ResponseRecorder) bool {
		return w.Code == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "Bearer" && w.Body.Len() == 0
	}

	placeholder := regexp.MustCompile(`\{[^}]+\}`)
	protected := 0
	err := chi.Walk(h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		path := placeholder.ReplaceAllString(strings.ReplaceAll(route, "*", "x1"), "x1")
		if auth.IsPublic(path) || method == "CONNECT" {
			return nil
		}
		protected++
		if w := send(method, path, ""); !challenged(w) {
			t.Errorf("%s %s without a credential: %d %q, want 401 with the challenge", method, path, w.Code, w.Body)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if protected < 300 {
		t.Fatalf("only %d protected routes walked", protected)
	}

	for _, c := range []struct {
		method, target, bearer string
		want                   int
	}{
		// paths no route serves: a discovering MCP client probes these
		{"GET", "/.well-known/oauth-authorization-server", "", 404},
		{"GET", "/.well-known/openid-configuration", "", 404},
		{"GET", "/.well-known/oauth-authorization-server/mcp", "", 404},
		{"POST", "/register", "", 404},
		{"GET", "/authorize", "", 404},
		{"GET", "/sse", "", 404},
		{"POST", "/messages", "", 404},
		{"GET", "/", "", 404},
		{"GET", "/api/v1/no-such-route", "", 404},
		{"GET", "/api/v1/project/x1/no-such-route", "", 404},
		{"GET", "/admin-api/v1/no-such-route", "", 404},
		{"GET", "/api/v1/no-such-route", "not-a-token", 404}, // a refused credential is no credential
		// a path a route serves under another method still asks for a credential; proxcloud-up.sh's probe is one
		{"DELETE", "/api/v1/project/x1/service", "", 401},
		{"GET", "/api/v1/user", "", 401},
		// chi routes on the escaped path: %2F stays inside the one segment, so this is a project route
		{"GET", "/api/v1/project/a%2Fb/service", "", 401},
		{"GET", "/api/v1/project/x1/service", "not-a-token", 401},
	} {
		w := send(c.method, c.target, c.bearer)
		switch {
		case c.want == 401 && !challenged(w):
			t.Errorf("%s %s: %d %q, want 401 with the challenge", c.method, c.target, w.Code, w.Body)
		case c.want == 404 && (w.Code != 404 || !strings.Contains(w.Body.String(), `"not_found"`)):
			t.Errorf("%s %s: %d %q, want the 404 envelope", c.method, c.target, w.Code, w.Body)
		}
	}
}
