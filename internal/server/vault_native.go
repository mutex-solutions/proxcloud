package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

// VaultNativeService is not a proxy. Every operation must resolve the current
// binding, site evidence, session and its login or person before it answers.
// The arguments start with the installation and the namespace.
type VaultNativeService interface {
	VaultAppNativeLogin(ctx context.Context, installation, namespace, role, secret string) (string, vault.NativeSession, error)
	VaultKubernetesLogin(ctx context.Context, installation, namespace, role, jwt string) (string, vault.NativeSession, error)
	// VaultNativeSignIn answers the address of the issuer. The browser brings its
	// code and state back to the client, which sends them to VaultNativeSignInFinish.
	VaultNativeSignIn(ctx context.Context, installation, namespace, role, redirect, nonce string) (string, error)
	VaultNativeSignInFinish(ctx context.Context, installation, namespace, state, code, nonce string) (string, vault.NativeSession, error)
	VaultAppRead(ctx context.Context, installation, namespace, token, path string, version uint64) (vault.Secret, error)
	VaultNativeSession(ctx context.Context, installation, namespace, token string) (vault.NativeSession, error)
	VaultNativeRevoke(ctx context.Context, installation, namespace, token string) error
	VaultNativeHistory(ctx context.Context, installation, namespace, token, path string) (vault.History, error)
	VaultNativeList(ctx context.Context, installation, namespace, token, dir string) ([]string, error)
	VaultNativeCapabilities(ctx context.Context, installation, namespace, token string, paths []string) (map[string][]string, error)
	// VaultNativeChange answers nil when the reply has no body.
	VaultNativeChange(ctx context.Context, installation, namespace, token, operation, name string, body []byte) (any, error)
}
type VaultEdgeAuthority interface {
	VaultEdgeIdentity(context.Context, string, string) error
	// VaultEdgeUI is the same check for the browser console, ErrNotFound when
	// the site does not serve it.
	VaultEdgeUI(ctx context.Context, installation, pin string) error
	VaultUIAsset(ctx context.Context, installation, path string) (vault.Asset, error)
}

var edgeURI = regexp.MustCompile(`^spiffe://proxcloud/vault-edge/(pi-[0-9a-f]{8})$`)
var nativeNamespace = regexp.MustCompile(`^p-[0-9a-f]{24}-[0-9a-f]{24}$`)
var nativeLoginID = regexp.MustCompile(`^[0-9a-f]{24}$`)
var nativeUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// NewVaultNativeServer is deliberately not mounted on the app, MCP, management
// or CSI routers. No fallback to a different API on this listener.
func NewVaultNativeServer(addr string, identity tls.Certificate, edgeRoots *x509.CertPool, authority VaultEdgeAuthority, ops VaultNativeService) (*http.Server, error) {
	if addr == "" || len(identity.Certificate) == 0 || identity.PrivateKey == nil || edgeRoots == nil || len(edgeRoots.Subjects()) == 0 || authority == nil || ops == nil {
		return nil, errors.New("vault: native listener configuration incomplete")
	}
	return &http.Server{Addr: addr, Handler: vaultNativeHandler{authority, ops}, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{identity}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: edgeRoots, SessionTicketsDisabled: true, NextProtos: []string{"http/1.1"}},
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: log.New(io.Discard, "", 0)}, nil
}

type vaultNativeHandler struct {
	authority VaultEdgeAuthority
	ops       VaultNativeService
}

func nativeFailure(w http.ResponseWriter, code int) {
	w.WriteHeader(code)
	_, _ = io.WriteString(w, `{"errors":["request refused"]}`)
}
func nativeError(w http.ResponseWriter, err error) {
	switch err {
	case vault.ErrInvalid:
		nativeFailure(w, 400)
	case vault.ErrDenied:
		nativeFailure(w, 403)
	case vault.ErrNotFound:
		nativeFailure(w, 404)
	case vault.ErrConflict:
		nativeFailure(w, 409)
	case vault.ErrRateLimited:
		nativeFailure(w, 429)
	case vault.ErrNoNewData:
		w.WriteHeader(503)
		_, _ = io.WriteString(w, `{"errors":["this vault takes no new data at the moment"]}`)
	default:
		nativeFailure(w, 503)
	}
}

func nativePeer(st *tls.ConnectionState) (id, pin string) {
	if st == nil || !st.HandshakeComplete || st.Version != tls.VersionTLS13 || len(st.VerifiedChains) == 0 || len(st.VerifiedChains[0]) == 0 || len(st.PeerCertificates) == 0 || st.PeerCertificates[0] == nil {
		return "", ""
	}
	leaf := st.VerifiedChains[0][0]
	if leaf == nil || leaf.IsCA || len(leaf.Raw) == 0 || !leaf.Equal(st.PeerCertificates[0]) || len(leaf.URIs) != 1 || leaf.URIs[0] == nil || time.Now().Before(leaf.NotBefore) || !time.Now().Before(leaf.NotAfter) ||
		leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 || !slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) || len(leaf.UnknownExtKeyUsage) != 0 ||
		len(leaf.DNSNames)+len(leaf.IPAddresses)+len(leaf.EmailAddresses) != 0 {
		return "", ""
	}
	m := edgeURI.FindStringSubmatch(leaf.URIs[0].String())
	if len(m) != 2 {
		return "", ""
	}
	h := sha256.Sum256(leaf.Raw)
	return m[1], hex.EncodeToString(h[:])
}
func nativeBearer(s string) bool {
	return len(s) > 0 && len(s) <= 8192 && strings.IndexFunc(s, func(r rune) bool { return r < '!' || r > '~' || r == ',' }) < 0
}
func oneHeader(h http.Header, k string) string {
	v := h.Values(k)
	if len(v) != 1 {
		return ""
	}
	return v[0]
}

func nativeCredentials(r io.Reader) (string, string, bool) {
	d := json.NewDecoder(io.LimitReader(r, 1025))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return "", "", false
	}
	var role, secret string
	for d.More() {
		k, err := d.Token()
		var s string
		if err != nil || d.Decode(&s) != nil || !nativeUUID.MatchString(s) {
			return "", "", false
		}
		switch k {
		case "role_id":
			if role != "" {
				return "", "", false
			}
			role = s
		case "secret_id":
			if secret != "" {
				return "", "", false
			}
			secret = s
		default:
			return "", "", false
		}
	}
	tok, err = d.Token()
	if err != nil || tok != json.Delim('}') || d.Decode(new(any)) != io.EOF || role == "" || secret == "" || role == secret {
		return "", "", false
	}
	return role, secret, true
}

// nativeAccountToken reads the login of a Kubernetes service account.
func nativeAccountToken(r io.Reader) (string, string, bool) {
	var in struct {
		Role string `json:"role"`
		JWT  string `json:"jwt"`
	}
	d := json.NewDecoder(io.LimitReader(r, nativeAccountBody+1))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || !nativeLoginID.MatchString(in.Role) || !nativeBearer(in.JWT) {
		return "", "", false
	}
	return in.Role, in.JWT, true
}

// nativeSignIn reads the start of a sign-in. The browser sends no nonce, and no
// role for the default one.
func nativeSignIn(r io.Reader) (role, redirect, nonce string, ok bool) {
	var in struct {
		Role     string `json:"role"`
		Redirect string `json:"redirect_uri"`
		Nonce    string `json:"client_nonce"`
	}
	d := json.NewDecoder(io.LimitReader(r, 1025))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
		return "", "", "", false
	}
	return in.Role, in.Redirect, in.Nonce, in.Redirect != ""
}

// nativeCallback reads what the issuer gave to the browser. The command line
// also sends an empty id_token. A namespace is never part of the query.
func nativeCallback(q url.Values) (state, code, nonce string, ok bool) {
	for k, v := range q {
		switch {
		case len(v) != 1:
			return "", "", "", false
		case k == "state" || k == "code" || k == "client_nonce" || k == "id_token" && v[0] == "":
		default:
			return "", "", "", false
		}
	}
	state, code = q.Get("state"), q.Get("code")
	return state, code, q.Get("client_nonce"), state != "" && code != ""
}

// nativePaths accepts one path or a list, as OpenBao does.
type nativePaths []string

func (p *nativePaths) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*p = nativePaths{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(p))
}

// The command line repeats its own token in the body. No other token has an
// answer here.
func nativeCapabilityPaths(r io.Reader, token string) ([]string, bool) {
	var in struct {
		Token *string     `json:"token"`
		Path  nativePaths `json:"path"`
		Paths nativePaths `json:"paths"`
	}
	d := json.NewDecoder(io.LimitReader(r, nativeCapabilityBody+1))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || in.Token != nil && *in.Token != token {
		return nil, false
	}
	paths := in.Paths
	if len(paths) == 0 {
		paths = in.Path
	}
	return paths, len(paths) > 0 && len(paths) <= 32 && !slices.ContainsFunc(paths, func(s string) bool { return s == "" || len(s) > 512 })
}

const (
	nativeCapabilityBody = 12 << 10
	nativeAccountBody    = 8 << 10
)

// As large as a request of the console.
const nativeChangeBody = 64 << 10

// nativeRoutes is the closed list of requests, by the names that the edge logs.
// files/native.cfg of the edge chart accepts the same list. The first group is
// a secret path, a Transit key or, for a list, a directory.
var nativeRoutes = []struct {
	name  string
	write bool // POST, or PUT as the OpenBao client sends every write
	uri   *regexp.Regexp
}{
	{"login", true, regexp.MustCompile(`^/v1/auth/approle/login$`)},
	{"kubernetes-login", true, regexp.MustCompile(`^/v1/auth/kubernetes/login$`)},
	{"signin-start", true, regexp.MustCompile(`^/v1/auth/oidc/oidc/auth_url$`)},
	{"signin-callback", false, regexp.MustCompile(`^/v1/auth/oidc/oidc/callback[?][A-Za-z0-9._~=&-]+$`)},
	{"revoke-self", true, regexp.MustCompile(`^/v1/auth/token/revoke-self$`)},
	{"capabilities-self", true, regexp.MustCompile(`^/v1/sys/capabilities-self$`)},
	{"lookup-self", false, regexp.MustCompile(`^/v1/auth/token/lookup-self$`)},
	{"read", false, regexp.MustCompile(`^/v1/secret/data/([^?]+)(?:[?]version=([1-9][0-9]*))?$`)},
	{"metadata", false, regexp.MustCompile(`^/v1/secret/metadata/([^?]+)$`)},
	{"list", false, regexp.MustCompile(`^/v1/secret/metadata(?:/([^?]+?))?/?[?]list=true$`)},
	{"write", true, regexp.MustCompile(`^/v1/secret/data/([^?]+)$`)},
	{"delete", true, regexp.MustCompile(`^/v1/secret/delete/([^?]+)$`)},
	{"undelete", true, regexp.MustCompile(`^/v1/secret/undelete/([^?]+)$`)},
	{"encrypt", true, regexp.MustCompile(`^/v1/transit/encrypt/([^/?]+)$`)},
	{"decrypt", true, regexp.MustCompile(`^/v1/transit/decrypt/([^/?]+)$`)},
	// The clients ask for the mount of the whole path that they want to use.
	{"mount", false, regexp.MustCompile(`^/v1/sys/internal/ui/mounts/secret(?:/(?:data|metadata))?(?:/([^?]+))?$`)},
}

func nativeRoute(r *http.Request) (route, path string, version uint64) {
	for _, n := range nativeRoutes {
		m := n.uri.FindStringSubmatch(r.RequestURI)
		if m == nil || n.write != (r.Method == http.MethodPost || r.Method == http.MethodPut) || !n.write && r.Method != http.MethodGet {
			continue
		}
		if len(m) > 1 && m[1] != "" && !vault.ValidPath(m[1]) {
			return "", "", 0
		}
		if len(m) > 2 && m[2] != "" {
			var err error
			if version, err = strconv.ParseUint(m[2], 10, 64); err != nil {
				return "", "", 0
			}
		}
		if len(m) > 1 {
			path = m[1]
		}
		return n.name, path, version
	}
	return "", "", 0
}

// nativeLogin delivers a new token, unless it could be one of the values that
// the caller sent or lives longer than its kind may.
func nativeLogin(w http.ResponseWriter, token string, session vault.NativeSession, err error, limit int, sent ...string) {
	if err != nil {
		nativeError(w, err)
		return
	}
	ttl := nativeTTL(session)
	if !nativeBearer(token) || ttl < 1 || ttl > limit || slices.Contains(sent, token) {
		nativeFailure(w, 503)
		return
	}
	policies := []string{session.Policy}
	_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": token, "lease_duration": ttl, "renewable": false, "token_type": "service", "orphan": true,
		"policies": policies, "token_policies": policies, "metadata": map[string]string{"role_name": session.Policy}}})
}

func nativeAnswer(w http.ResponseWriter, data any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// nativeSecret is a live version: Vault gives no value of another one. The
// Agent takes a secret without a deletion_time for a deleted one.
func nativeSecret(version uint64, fields map[string]string) map[string]any {
	return map[string]any{"data": fields, "metadata": map[string]any{"version": version, "deletion_time": "", "destroyed": false}}
}

func (h vaultNativeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if route := nativeUI(r.RequestURI); route != "" {
		h.serveUI(w, r, route)
		return
	}
	// Never normalize into a different route. The exact raw origin-form target
	// must agree with the parser. No other namespace source is accepted.
	if r.URL == nil || r.URL.RawPath != "" || r.URL.ForceQuery || r.RequestURI != r.URL.RequestURI() || strings.ContainsAny(r.RequestURI, "%\\#") {
		nativeFailure(w, 404)
		return
	}
	route, path, version := nativeRoute(r)
	if route == "" {
		nativeFailure(w, 404)
		return
	}
	if len(r.TransferEncoding) > 0 || len(r.Trailer) > 0 {
		nativeFailure(w, 400)
		return
	}
	for k := range r.Header {
		key := strings.ToLower(k)
		// Reject by name alone, even for empty headers. Never read cookie values.
		switch key {
		case "cookie", "authorization", "upgrade", "content-encoding":
			nativeFailure(w, 400)
			return
		}
		if strings.HasPrefix(key, "x-vault-") && key != "x-vault-token" && key != "x-vault-namespace" && key != "x-vault-request" || strings.HasPrefix(key, "x-proxcloud-") || strings.HasPrefix(key, "x-forwarded-") || key == "forwarded" {
			nativeFailure(w, 400)
			return
		}
	}
	// The OpenBao command line and Agent end every namespace with a slash.
	ns := strings.TrimSuffix(oneHeader(r.Header, "X-Vault-Namespace"), "/")
	if !nativeNamespace.MatchString(ns) {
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
	if err := h.authority.VaultEdgeIdentity(ctx, id, pin); err != nil {
		nativeError(w, err)
		return
	}
	limit := int64(0)
	switch route {
	case "login", "signin-start":
		limit = 1024
	case "kubernetes-login":
		limit = nativeAccountBody
	case "capabilities-self":
		limit = nativeCapabilityBody
	case "write", "delete", "undelete", "encrypt", "decrypt":
		limit = nativeChangeBody
	}
	// The OpenBao client sends JSON without a content type, its browser console with a charset.
	ct := r.Header.Values("Content-Type")
	if limit == 0 && r.ContentLength != 0 || limit > 0 && (r.ContentLength < 1 || r.ContentLength > limit || len(ct) > 0 && !slices.Equal(ct, []string{"application/json"}) && !slices.Equal(ct, []string{"application/json; charset=utf-8"})) {
		nativeFailure(w, 400)
		return
	}
	if route == "login" || route == "kubernetes-login" {
		read, login := nativeCredentials, h.ops.VaultAppNativeLogin
		if route == "kubernetes-login" {
			read, login = nativeAccountToken, h.ops.VaultKubernetesLogin
		}
		role, secret, ok := read(r.Body)
		// External Secrets Operator sends its ended token with the next login. It is never read.
		if route == "login" && len(r.Header.Values("X-Vault-Token")) != 0 || !ok {
			nativeFailure(w, 400)
			return
		}
		token, session, err := login(ctx, id, ns, role, secret)
		nativeLogin(w, token, session, err, 300, role, secret)
		return
	}
	if route == "signin-start" || route == "signin-callback" {
		var role, redirect, state, code, nonce string
		ok := len(r.Header.Values("X-Vault-Token")) == 0
		if ok && route == "signin-start" {
			role, redirect, nonce, ok = nativeSignIn(r.Body)
		} else if ok {
			state, code, nonce, ok = nativeCallback(r.URL.Query())
		}
		if !ok {
			nativeFailure(w, 400)
			return
		}
		if route == "signin-callback" {
			token, session, err := h.ops.VaultNativeSignInFinish(ctx, id, ns, state, code, nonce)
			nativeLogin(w, token, session, err, 3600, state, code)
			return
		}
		address, err := h.ops.VaultNativeSignIn(ctx, id, ns, role, redirect, nonce)
		if err != nil {
			nativeError(w, err)
			return
		}
		nativeAnswer(w, map[string]string{"auth_url": address})
		return
	}
	token := oneHeader(r.Header, "X-Vault-Token")
	if !nativeBearer(token) {
		nativeFailure(w, 400)
		return
	}
	switch route {
	case "read":
		s, err := h.ops.VaultAppRead(ctx, id, ns, token, path, version)
		if err != nil {
			nativeError(w, err)
			return
		}
		fields := s.Reveal()
		if s.Version == 0 || (version != 0 && s.Version != version) || !vault.ValidFields(fields) {
			nativeFailure(w, 503)
			return
		}
		nativeAnswer(w, nativeSecret(s.Version, fields))
	case "metadata":
		history, err := h.ops.VaultNativeHistory(ctx, id, ns, token, path)
		if err != nil {
			nativeError(w, err)
			return
		}
		versions := map[string]any{}
		for _, v := range history.Versions {
			deleted := ""
			if v.Deleted {
				deleted = v.DeletedAt.Format(time.RFC3339Nano)
			}
			versions[strconv.FormatUint(v.Number, 10)] = map[string]any{"created_time": v.CreatedAt, "deletion_time": deleted, "destroyed": v.Destroyed}
		}
		nativeAnswer(w, map[string]any{"current_version": history.Current, "created_time": history.CreatedAt, "versions": versions})
	case "list":
		keys, err := h.ops.VaultNativeList(ctx, id, ns, token, path)
		if err != nil {
			nativeError(w, err)
			return
		}
		nativeAnswer(w, map[string]any{"keys": keys})
	case "capabilities-self":
		paths, ok := nativeCapabilityPaths(r.Body, token)
		if !ok {
			nativeFailure(w, 400)
			return
		}
		granted, err := h.ops.VaultNativeCapabilities(ctx, id, ns, token, paths)
		if err != nil {
			nativeError(w, err)
			return
		}
		if len(paths) == 1 {
			granted["capabilities"] = granted[paths[0]]
		}
		nativeAnswer(w, granted)
	case "write", "delete", "undelete", "encrypt", "decrypt":
		body, err := io.ReadAll(io.LimitReader(r.Body, limit))
		if err != nil {
			nativeFailure(w, 400)
			return
		}
		data, err := h.ops.VaultNativeChange(ctx, id, ns, token, route, path, body)
		if err != nil {
			nativeError(w, err)
			return
		}
		if data == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		nativeAnswer(w, data)
	case "revoke-self":
		if err := h.ops.VaultNativeRevoke(ctx, id, ns, token); err != nil {
			nativeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default: // lookup-self and mount
		session, err := h.ops.VaultNativeSession(ctx, id, ns, token)
		if err != nil {
			nativeError(w, err)
			return
		}
		if route == "mount" {
			nativeAnswer(w, map[string]any{"path": "secret/", "type": "kv", "options": map[string]string{"version": "2"}})
			return
		}
		nativeAnswer(w, map[string]any{"id": token, "type": "service", "policies": []string{session.Policy}, "ttl": nativeTTL(session), "expire_time": session.Expires,
			"renewable": false, "orphan": true, "num_uses": 0, "meta": nil})
	}
}

func nativeTTL(s vault.NativeSession) int { return int(time.Until(s.Expires) / time.Second) }
