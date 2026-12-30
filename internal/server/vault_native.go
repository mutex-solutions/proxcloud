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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

// VaultNativeService is not a proxy. Both operations must resolve the current
// binding, site evidence, session and exact app grant before returning data.
type VaultNativeService interface {
	VaultAppNativeLogin(context.Context, string, string, string, string) (string, int, error)
	VaultAppRead(context.Context, string, string, string, string, uint64) (vault.Secret, error)
}
type VaultEdgeAuthority interface {
	VaultEdgeIdentity(context.Context, string, string) error
}

var edgeURI = regexp.MustCompile(`^spiffe://proxcloud/vault-edge/(pi-[0-9a-f]{8})$`)
var nativeNamespace = regexp.MustCompile(`^p-[0-9a-f]{24}-[0-9a-f]{24}$`)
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

func (h vaultNativeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Never normalize into a different route. The exact raw origin-form target
	// must agree with the parser. No other namespace source is accepted.
	if r.URL == nil || r.URL.RawPath != "" || r.URL.ForceQuery || r.RequestURI != r.URL.RequestURI() || strings.ContainsAny(r.RequestURI, "%\\#") {
		nativeFailure(w, 404)
		return
	}
	login := r.Method == http.MethodPost && r.URL.Path == "/v1/auth/approle/login" && r.URL.RawQuery == ""
	path, has := strings.CutPrefix(r.URL.Path, "/v1/secret/data/")
	read := r.Method == http.MethodGet && has && vault.ValidPath(path)
	if !login && !read {
		nativeFailure(w, 404)
		return
	}
	var version uint64
	if r.URL.RawQuery != "" {
		v, ok := strings.CutPrefix(r.URL.RawQuery, "version=")
		n, err := strconv.ParseUint(v, 10, 64)
		if !read || !ok || err != nil || n == 0 || strconv.FormatUint(n, 10) != v {
			nativeFailure(w, 400)
			return
		}
		version = n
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
	ns := oneHeader(r.Header, "X-Vault-Namespace")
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
	if login {
		ct := oneHeader(r.Header, "Content-Type")
		if len(r.Header.Values("X-Vault-Token")) != 0 || r.ContentLength < 1 || r.ContentLength > 1024 || ct != "application/json" {
			nativeFailure(w, 400)
			return
		}
		role, secret, ok := nativeCredentials(r.Body)
		if !ok {
			nativeFailure(w, 400)
			return
		}
		token, ttl, err := h.ops.VaultAppNativeLogin(ctx, id, ns, role, secret)
		if err != nil {
			nativeError(w, err)
			return
		}
		if !nativeBearer(token) || ttl < 1 || ttl > 300 || token == secret || token == role {
			nativeFailure(w, 503)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": token, "lease_duration": ttl, "renewable": false, "token_type": "service"}})
		return
	}
	token := oneHeader(r.Header, "X-Vault-Token")
	if !nativeBearer(token) || r.ContentLength != 0 {
		nativeFailure(w, 400)
		return
	}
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
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": fields, "metadata": map[string]uint64{"version": s.Version}}})
}
