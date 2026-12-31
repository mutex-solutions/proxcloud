package server

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// uiHealth is the state that the console asks for before a sign-in.
const uiHealth = "/v1/sys/health?standbycode=200&sealedcode=200&uninitcode=200&drsecondarycode=200&performancestandbycode=200"

// The pages of the console are views of one file.
var uiView = regexp.MustCompile(`^/ui/vault(/|$)`)

// nativeUI names the requests that only the browser console of OpenBao sends.
// files/native.cfg of the edge chart has the same names for its log.
func nativeUI(uri string) string {
	switch uri {
	case uiHealth:
		return "ui-health"
	case "/v1/sys/seal-status":
		return "ui-seal"
	case "/v1/sys/internal/ui/mounts":
		return "ui-mounts"
	}
	if strings.HasPrefix(uri, "/ui/") {
		return "ui"
	}
	return ""
}

// serveUI gives the console its static files and the little that it must know
// before a sign-in. That is the same for every namespace, so it does not tell
// which ones exist. No data is served here: each other request of the console
// is one of nativeRoutes, with its own authorization.
func (h vaultNativeHandler) serveUI(w http.ResponseWriter, r *http.Request, route string) {
	tokens := r.Header.Values("X-Vault-Token")
	switch {
	case r.Method != http.MethodGet || r.URL == nil:
		nativeFailure(w, 404)
		return
	case r.ContentLength != 0 || len(r.TransferEncoding) > 0 || len(tokens) > 0 && route != "ui-mounts":
		nativeFailure(w, 400)
		return
	}
	id, pin := nativePeer(r.TLS)
	if h.authority == nil || h.ops == nil || id == "" {
		nativeFailure(w, 403)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := h.authority.VaultEdgeUI(ctx, id, pin); err != nil {
		nativeError(w, err)
		return
	}
	switch route {
	case "ui":
		h.uiAsset(ctx, w, id, r.URL.Path)
	case "ui-health": // a sealed Vault does not even serve the page
		_, _ = w.Write([]byte(`{"initialized":true,"sealed":false,"standby":false,"performance_standby":false}`))
	case "ui-seal":
		_, _ = w.Write([]byte(`{"type":"static","initialized":true,"sealed":false,"t":1,"n":1,"progress":0}`))
	case "ui-mounts":
		ns := strings.TrimSuffix(oneHeader(r.Header, "X-Vault-Namespace"), "/")
		if !nativeNamespace.MatchString(ns) || len(tokens) > 0 && !nativeBearer(oneHeader(r.Header, "X-Vault-Token")) {
			nativeFailure(w, 400)
			return
		}
		if len(tokens) == 0 {
			nativeAnswer(w, map[string]any{"auth": map[string]any{"oidc/": map[string]any{"type": "oidc", "description": ""}}, "secret": map[string]any{}})
			return
		}
		if _, err := h.ops.VaultNativeSession(ctx, id, ns, tokens[0]); err != nil {
			nativeError(w, err)
			return
		}
		nativeAnswer(w, map[string]any{"auth": map[string]any{}, "secret": map[string]any{"secret/": map[string]any{"type": "kv", "description": "", "options": map[string]string{"version": "2"}}}})
	}
}

// uiAsset never sends the query on: the issuer returns the browser to a page
// with its code there, which only the page itself reads.
func (h vaultNativeHandler) uiAsset(ctx context.Context, w http.ResponseWriter, id, path string) {
	if uiView.MatchString(path) {
		path = "/ui/"
	}
	a, err := h.authority.VaultUIAsset(ctx, id, path)
	if err != nil {
		nativeError(w, err)
		return
	}
	w.Header().Set("Content-Type", a.Type)
	for k, v := range map[string]string{"Content-Encoding": a.Encoding, "Content-Security-Policy": a.Policy} {
		if v != "" {
			w.Header().Set(k, v)
		}
	}
	_, _ = w.Write(a.Body)
}
