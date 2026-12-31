package server

import (
	"crypto/tls"
	"net/http/httptest"
	"strings"
	"testing"
)

func uiRequest(t *testing.T, method, uri, ns, token, body string, ui bool) (*httptest.ResponseRecorder, *nativeStub, string) {
	t.Helper()
	peer, s := nativeRequest()
	s.ui = ui
	r := httptest.NewRequest(method, uri, strings.NewReader(body))
	r.TLS = peer.TLS
	if ns != "" {
		r.Header.Set("X-Vault-Namespace", ns)
	}
	if token != "" {
		r.Header.Set("X-Vault-Token", token)
	}
	w := httptest.NewRecorder()
	(vaultNativeHandler{s, s}).ServeHTTP(w, r)
	return w, s, edgeRouteUI(t, r, ui)
}

// The requests that the browser console of OpenBao 2.7.4 sends, as its sources
// have them, before and after a sign-in.
func TestVaultNativeConsole(t *testing.T) {
	const ns, token = nativeTestNS, "opaque-test-token"
	for _, tc := range []struct{ name, method, uri, ns, token, body, route, asset, answer string }{
		{"page", "GET", "/ui/", "", "", "", "ui", "/ui/", "a file"},
		{"link of the console", "GET", "/ui/vault/auth?namespace=" + ns + "&with=oidc%2F", "", "", "", "ui", "/ui/", "a file"},
		{"back from the issuer", "GET", "/ui/vault/auth/oidc/oidc/callback?state=st_x,ns=" + ns + "&code=a.b&iss=https%3A%2F%2Fid.example.org", "", "", "", "ui", "/ui/", "a file"},
		{"script", "GET", "/ui/assets/vault-0a1b.js", "", "", "", "ui", "/ui/assets/vault-0a1b.js", "a file"},
		{"health", "GET", uiHealth, "", "", "", "ui-health", "", `"initialized":true,"sealed":false`},
		{"seal", "GET", "/v1/sys/seal-status", "", "", "", "ui-seal", "", `"sealed":false`},
		{"methods", "GET", "/v1/sys/internal/ui/mounts", ns, "", "", "ui-mounts", "", `{"data":{"auth":{"oidc/":{"description":"","type":"oidc"}},"secret":{}}}`},
		{"methods of another", "GET", "/v1/sys/internal/ui/mounts", strings.ReplaceAll(ns, "1", "3"), "", "", "ui-mounts", "", `{"data":{"auth":{"oidc/":{"description":"","type":"oidc"}},"secret":{}}}`},
		{"engines", "GET", "/v1/sys/internal/ui/mounts", ns, token, "", "ui-mounts", "", `"secret":{"secret/":{"description":"","options":{"version":"2"},"type":"kv"}}`},
		{"list", "GET", "/v1/secret/metadata/?list=true", ns, token, "", "list", "", `{"data":{"keys":["api/","db"]}}`},
		{"list of a directory", "GET", "/v1/secret/metadata/shop/api/?list=true", ns, token, "", "list", "", `{"data":{"keys":["api/","db"]}}`},
	} {
		w, s, edge := uiRequest(t, tc.method, tc.uri, tc.ns, tc.token, tc.body, true)
		if w.Code != 200 || edge != tc.route || s.asset != tc.asset || !strings.Contains(w.Body.String(), tc.answer) || w.Header().Get("Cache-Control") != "no-store" {
			t.Error(tc.name, w.Code, edge, s.asset, w.Body)
		}
		if used := s.calls > 0; used != (tc.token != "") {
			t.Error(tc.name, "asked the project before a sign-in, or not after it")
		}
		if h := w.Header(); tc.route == "ui" && (h.Get("Content-Type") != "text/html" || h.Get("Content-Encoding") != "gzip" || h.Get("Content-Security-Policy") != "default-src 'none'" || h.Get("X-Content-Type-Options") != "nosniff") {
			t.Error(tc.name, h)
		}
		// Switched off there is no console, whatever the edge lets through.
		w, s, edge = uiRequest(t, tc.method, tc.uri, tc.ns, tc.token, tc.body, false)
		if edge != "refused" || strings.HasPrefix(tc.route, "ui") && (w.Code != 404 || s.asset != "" || s.calls != 0) {
			t.Error(tc.name, "while switched off", w.Code, edge)
		}
	}
}

func TestVaultNativeConsoleClosed(t *testing.T) {
	const ns, mounts = nativeTestNS, "/v1/sys/internal/ui/mounts"
	for _, tc := range []struct {
		name, method, uri, ns, token, body string
		want                               int
	}{
		{"write to a file", "POST", "/ui/", "", "", "{}", 404},
		{"HEAD of a file", "HEAD", "/ui/", "", "", "", 404},
		{"file with a token", "GET", "/ui/", "", "opaque-test-token", "", 400},
		{"file with a body", "GET", "/ui/", "", "", "{}", 400},
		{"no such file", "GET", "/ui/assets/none.js", "", "", "", 404},
		{"health with a token", "GET", uiHealth, "", "opaque-test-token", "", 400},
		{"other health", "GET", "/v1/sys/health", ns, "", "", 404},
		{"unseal", "PUT", "/v1/sys/seal-status", "", "", "{}", 404},
		{"methods without a namespace", "GET", mounts, "", "", "", 400},
		{"methods of the root", "GET", mounts, "root", "", "", 400},
		{"engines of another person", "GET", mounts, ns, "other-token", "", 403},
		{"other engine", "GET", mounts + "/transit", ns, "opaque-test-token", "", 404},
		{"namespaces", "GET", "/v1/sys/internal/ui/namespaces", ns, "opaque-test-token", "", 404},
		{"data without a token", "GET", "/v1/secret/data/shop/db", ns, "", "", 400},
		{"data without a namespace", "GET", "/v1/secret/data/shop/db", "", "opaque-test-token", "", 400},
		{"list without a token", "GET", "/v1/secret/metadata/?list=true", ns, "", "", 400},
		{"list of another person", "GET", "/v1/secret/metadata/?list=true", ns, "other-token", "", 403},
	} {
		w, _, _ := uiRequest(t, tc.method, tc.uri, tc.ns, tc.token, tc.body, true)
		if w.Code != tc.want || strings.Contains(w.Body.String(), "a file") {
			t.Error(tc.name, w.Code, w.Body)
		}
	}
	// Only the enrolled edge gets the page.
	peer, s := nativeRequest()
	s.ui, s.pin = true, "other"
	for _, tls := range []*tls.ConnectionState{nil, peer.TLS} {
		r := httptest.NewRequest("GET", "/ui/", nil)
		r.TLS = tls
		w := httptest.NewRecorder()
		if (vaultNativeHandler{s, s}).ServeHTTP(w, r); w.Code != 403 || s.asset != "" {
			t.Error("served to an unknown peer", w.Code)
		}
	}
}
