package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/mutex-solutions/proxcloud/deploy"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

const nativeTestNS = "p-111111111111111111111111-222222222222222222222222"
const nativeBody = `{"role_id":"aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa","secret_id":"bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"}`

const nativeAccount = `{"jwt":"head.claims.signature","role":"333333333333333333333333"}`

type nativeStub struct {
	pin             string
	calls           int
	readToken, path string
	version         uint64
	denied          bool
	op              string // the last operation with a session
	ui              bool
	asset           string // the last file of the browser console
}

func (s *nativeStub) VaultEdgeUI(ctx context.Context, id, pin string) error {
	if err := s.VaultEdgeIdentity(ctx, id, pin); err != nil || s.ui {
		return err
	}
	return vault.ErrNotFound
}
func (s *nativeStub) VaultUIAsset(_ context.Context, id, path string) (vault.Asset, error) {
	s.asset = path
	if id != "pi-0123abcd" || path == "/ui/assets/none.js" {
		return vault.Asset{}, vault.ErrNotFound
	}
	return vault.Asset{Body: []byte("a file"), Type: "text/html", Encoding: "gzip", Policy: "default-src 'none'"}, nil
}

func (s *nativeStub) VaultEdgeIdentity(_ context.Context, id, pin string) error {
	if id != "pi-0123abcd" || s.pin != pin {
		return vault.ErrDenied
	}
	return nil
}
func (s *nativeStub) VaultAppNativeLogin(_ context.Context, id, ns, role, secret string) (string, vault.NativeSession, error) {
	s.calls++
	if s.denied || id != "pi-0123abcd" || ns != nativeTestNS {
		return "", vault.NativeSession{}, vault.ErrDenied
	}
	return "opaque-test-token", vault.NativeSession{Policy: "pc-app-test", Expires: time.Now().Add(300 * time.Second)}, nil
}
func (s *nativeStub) VaultKubernetesLogin(ctx context.Context, id, ns, role, jwt string) (string, vault.NativeSession, error) {
	if role != "333333333333333333333333" || jwt != "head.claims.signature" {
		return "", vault.NativeSession{}, vault.ErrInvalid
	}
	s.op = "account"
	return s.VaultAppNativeLogin(ctx, id, ns, role, jwt)
}
func (s *nativeStub) VaultNativeSignIn(_ context.Context, id, ns, role, redirect, nonce string) (string, error) {
	s.calls++
	s.op, s.path = "sign-in", strings.Join([]string{role, redirect, nonce}, " ")
	if id != "pi-0123abcd" || ns != nativeTestNS {
		return "", vault.ErrDenied
	}
	return "https://id.example.org/auth?state=st_x", nil
}
func (s *nativeStub) VaultNativeSignInFinish(_ context.Context, id, ns, state, code, nonce string) (string, vault.NativeSession, error) {
	s.calls++
	s.op, s.path = "signed-in", strings.Join([]string{state, code, nonce}, " ")
	if s.denied || id != "pi-0123abcd" || ns != nativeTestNS {
		return "", vault.NativeSession{}, vault.ErrDenied
	}
	return "opaque-test-token", vault.NativeSession{Policy: "pc-kv-cli-read", Expires: time.Now().Add(time.Hour)}, nil
}
func (s *nativeStub) session(op, id, ns, token, path string) error {
	s.calls++
	s.op, s.readToken, s.path = op, token, path
	if id != "pi-0123abcd" || ns != nativeTestNS || token != "opaque-test-token" {
		return vault.ErrDenied
	}
	return nil
}
func (s *nativeStub) VaultNativeSession(_ context.Context, id, ns, token string) (vault.NativeSession, error) {
	return vault.NativeSession{Policy: "pc-kv-cli-read", Expires: time.Now().Add(time.Hour)}, s.session("lookup", id, ns, token, "")
}
func (s *nativeStub) VaultNativeRevoke(_ context.Context, id, ns, token string) error {
	return s.session("revoke", id, ns, token, "")
}
func (s *nativeStub) VaultNativeHistory(_ context.Context, id, ns, token, path string) (vault.History, error) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return vault.History{Current: 2, CreatedAt: at, ItemID: "private-item", Versions: []vault.Version{{Number: 2, CreatedAt: at}, {Number: 1, CreatedAt: at, Deleted: true, DeletedAt: at}}}, s.session("history", id, ns, token, path)
}
func (s *nativeStub) VaultNativeList(_ context.Context, id, ns, token, dir string) ([]string, error) {
	return []string{"api/", "db"}, s.session("list", id, ns, token, dir)
}
func (s *nativeStub) VaultNativeCapabilities(_ context.Context, id, ns, token string, paths []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, p := range paths {
		out[p] = []string{"read"}
	}
	return out, s.session("capabilities", id, ns, token, strings.Join(paths, " "))
}
func (s *nativeStub) VaultNativeChange(_ context.Context, id, ns, token, op, name string, body []byte) (any, error) {
	if err := s.session(op, id, ns, token, name); err != nil || strings.HasSuffix(op, "delete") {
		return nil, err
	}
	return map[string]string{"got": string(body)}, nil
}
func (s *nativeStub) VaultAppRead(_ context.Context, id, ns, token, path string, v uint64) (vault.Secret, error) {
	s.calls++
	s.readToken, s.path, s.version = token, path, v
	return vault.Secret{}, vault.ErrNotFound
}
func nativeRequest() (*http.Request, *nativeStub) {
	r := httptest.NewRequest("POST", "/v1/auth/approle/login", strings.NewReader(nativeBody))
	u, _ := url.Parse("spiffe://proxcloud/vault-edge/pi-0123abcd")
	cert := &x509.Certificate{Raw: []byte("fake verified leaf"), URIs: []*url.URL{u}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	r.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13, PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Vault-Namespace", nativeTestNS)
	_, pin := nativePeer(r.TLS)
	return r, &nativeStub{pin: pin}
}

func TestVaultNativeDedicatedPeer(t *testing.T) {
	for _, which := range []string{"handshake incomplete", "older TLS", "server auth", "dual use", "unrestricted", "DNS SAN", "second URI", "expired", "CA", "wrong usage"} {
		t.Run(which, func(t *testing.T) {
			r, _ := nativeRequest()
			c := r.TLS.PeerCertificates[0]
			switch which {
			case "handshake incomplete":
				r.TLS.HandshakeComplete = false
			case "older TLS":
				r.TLS.Version = tls.VersionTLS12
			case "server auth":
				c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			case "dual use":
				c.ExtKeyUsage = append(c.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
			case "unrestricted":
				c.ExtKeyUsage = nil
			case "DNS SAN":
				c.DNSNames = []string{"vault.invalid"}
			case "second URI":
				c.URIs = append(c.URIs, c.URIs[0])
			case "expired":
				c.NotAfter = time.Now().Add(-time.Hour)
			case "CA":
				c.IsCA = true
			case "wrong usage":
				c.KeyUsage = x509.KeyUsageCertSign
			}
			if id, pin := nativePeer(r.TLS); id != "" || pin != "" {
				t.Fatal("ambiguous or invalid peer accepted")
			}
		})
	}
}
func TestVaultNativeDispatch(t *testing.T) {
	r, s := nativeRequest()
	h := vaultNativeHandler{s, s}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || s.calls != 1 || !strings.Contains(w.Body.String(), `"client_token":"opaque-test-token"`) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("valid login refused or cached")
	}
	r2 := httptest.NewRequest("GET", "/v1/secret/data/example/db?version=7", nil)
	r2.TLS = r.TLS
	r2.Header.Set("X-Vault-Namespace", nativeTestNS)
	r2.Header.Set("X-Vault-Token", "original-token")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r2)
	if w.Code != 404 || s.calls != 2 || s.readToken != "original-token" || s.path != "example/db" || s.version != 7 {
		t.Fatal("read lost checked namespace or original app token")
	}
}

// edgeRoute decides as the HAProxy of the workload edge does, from the rules in
// its configuration. Only the tests that these rules use are known here.
func edgeRoute(t *testing.T, r *http.Request) string { return edgeRouteUI(t, r, false) }

func edgeRouteUI(t *testing.T, r *http.Request, ui bool) string {
	t.Helper()
	var config strings.Builder
	values := map[string]any{"privateHost": "vault.example.org", "ui": map[string]any{"enabled": ui}, "native": map[string]any{"portalHost": "portal.example.org", "portalAddress": "192.0.2.1"}}
	if err := template.Must(template.New("").Parse(deploy.VaultNativeConfig)).Execute(&config, map[string]any{"Values": values}); err != nil {
		t.Fatal(err)
	}
	acls := map[string]func(string) bool{}
	route := "refused"
	for line := range strings.Lines(config.String()) {
		words := strings.Fields(line)
		switch {
		case len(words) > 3 && words[0] == "acl" && words[2] == "url_reg":
			acls[words[1]] = regexp.MustCompile(words[3]).MatchString
		case len(words) > 4 && words[0] == "acl" && strings.Join(words[2:4], " ") == "url -m":
			acls[words[1]] = func(url string) bool { return url == words[5] }
		case len(words) > 3 && words[0] == "acl" && words[2] == "path_beg":
			acls[words[1]] = func(url string) bool { path, _, _ := strings.Cut(url, "?"); return strings.HasPrefix(path, words[3]) }
		case strings.HasPrefix(strings.TrimSpace(line), "http-request set-var(txn.route) str(") && !strings.Contains(line, "str(refused)"):
			name, rest, _ := strings.Cut(strings.SplitN(line, "str(", 2)[1], ") if ")
			acl, rest, _ := strings.Cut(rest, " ")
			if acls[acl] == nil {
				t.Fatal("rule without its acl", acl)
			}
			ok := acls[acl](r.RequestURI)
			for _, m := range regexp.MustCompile(`(!?)\{ ([^}]+) \}`).FindAllStringSubmatch(rest, -1) {
				var match bool
				test := strings.Fields(m[2])
				n, _ := strconv.ParseInt(test[len(test)-1], 10, 64)
				switch strings.Join(test[:len(test)-1], " ") {
				case "method", "method POST":
					match = slices.Contains(test[1:], r.Method)
				case "req.fhdr_cnt(X-Vault-Token) eq":
					match = int64(len(r.Header.Values("X-Vault-Token"))) == n
				case "req.fhdr_cnt(X-Vault-Token) le":
					match = int64(len(r.Header.Values("X-Vault-Token"))) <= n
				case "req.hdr_val(content-length) gt":
					match = r.ContentLength > n
				case "req.hdr_val(content-length) le":
					match = r.ContentLength <= n
				default:
					t.Fatal("unknown edge test", m[2])
				}
				ok = ok && match == (m[1] == "")
			}
			if ok {
				route = name
			}
		}
	}
	return route
}

// The requests of the pinned OpenBao 2.7.4 clients, as its sources send them:
// writes are PUT without a content type, a list is a GET, the namespace ends
// with a slash, and each KV command first asks for the mount of its path. The
// Agent does so for a template.
func TestVaultNativeClientRequests(t *testing.T) {
	const bearer = "opaque-test-token"
	self := `{"path":"secret/data/shop/db","token":"` + bearer + `"}`
	deep := strings.Repeat("a/", 7) + "a"
	namespace := regexp.MustCompile(regexp.MustCompile(`X-Vault-Namespace\) -m reg (\S+)`).FindStringSubmatch(deploy.VaultNativeConfig)[1])
	if !namespace.MatchString(nativeTestNS) || !namespace.MatchString(nativeTestNS+"/") || namespace.MatchString(nativeTestNS+"//") || namespace.MatchString(nativeTestNS+"/a") {
		t.Error("wrong namespaces at the edge")
	}
	if b, _ := json.Marshal(nativeSecret(7, map[string]string{"user": "demo"})); string(b) != `{"data":{"user":"demo"},"metadata":{"deletion_time":"","destroyed":false,"version":7}}` {
		t.Error("the Agent takes this secret for a deleted one", string(b))
	}
	for _, tc := range []struct{ name, method, uri, body, route, op, path, answer string }{
		{"agent login", "PUT", "/v1/auth/approle/login", nativeBody, "login", "", "", `"metadata":{"role_name":"pc-app-test"},"orphan":true,"policies":["pc-app-test"],"renewable":false`},
		{"direct login", "POST", "/v1/auth/approle/login", nativeBody, "login", "", "", `"client_token":"opaque-test-token"`},
		// External Secrets Operator uses the same client. An ended token of its own goes with the next login.
		{"account login", "PUT", "/v1/auth/kubernetes/login", nativeAccount, "kubernetes-login", "account", "", `"client_token":"opaque-test-token","lease_duration":299,"metadata":{"role_name":"pc-app-test"},"orphan":true,"policies":["pc-app-test"],"renewable":false`},
		{"account direct login", "POST", "/v1/auth/kubernetes/login", nativeAccount, "kubernetes-login", "account", "", `"client_token":"opaque-test-token"`},
		{"login -method=oidc", "PUT", "/v1/auth/oidc/oidc/auth_url", `{"client_nonce":"n1","redirect_uri":"http://localhost:8250/oidc/callback","role":""}`, "signin-start", "sign-in", " http://localhost:8250/oidc/callback n1", `{"data":{"auth_url":"https://id.example.org/auth?state=st_x"}}`},
		{"browser sign-in", "POST", "/v1/auth/oidc/oidc/auth_url", `{"redirect_uri":"https://vault.example.org/ui/vault/auth/oidc/oidc/callback?namespace=` + nativeTestNS + `"}`, "signin-start", "sign-in", " https://vault.example.org/ui/vault/auth/oidc/oidc/callback?namespace=" + nativeTestNS + " ", `"auth_url"`},
		{"login callback", "GET", "/v1/auth/oidc/oidc/callback?client_nonce=n1&code=a.b-c.d&id_token=&state=st_x", "", "signin-callback", "signed-in", "st_x a.b-c.d n1", `{"auth":{"client_token":"opaque-test-token","lease_duration":3599,"metadata":{"role_name":"pc-kv-cli-read"},"orphan":true,"policies":["pc-kv-cli-read"],"renewable":false`},
		{"browser callback", "GET", "/v1/auth/oidc/oidc/callback?state=st_x&code=a.b-c.d", "", "signin-callback", "signed-in", "st_x a.b-c.d ", `"client_token":"opaque-test-token"`},
		{"agent template", "GET", "/v1/sys/internal/ui/mounts/secret/data/shop/db", "", "mount", "lookup", "", `{"data":{"options":{"version":"2"},"path":"secret/","type":"kv"}}`},
		{"login", "GET", "/v1/auth/token/lookup-self", "", "lookup-self", "lookup", "", `"id":"opaque-test-token","meta":null,"num_uses":0,"orphan":true,"policies":["pc-kv-cli-read"],"renewable":false,"ttl":3599,"type":"service"`},
		{"kv get -mount", "GET", "/v1/sys/internal/ui/mounts/secret", "", "mount", "lookup", "", `"version":"2"`},
		{"kv get", "GET", "/v1/sys/internal/ui/mounts/secret/shop/db", "", "mount", "lookup", "", `"version":"2"`},
		{"kv get data", "GET", "/v1/secret/data/shop/db", "", "read", "", "shop/db", "request refused"},
		{"kv get -version", "GET", "/v1/secret/data/shop/db?version=3", "", "read", "", "shop/db", "request refused"},
		{"kv list", "GET", "/v1/secret/metadata?list=true", "", "list", "list", "", `{"data":{"keys":["api/","db"]}}`},
		{"kv list shop", "GET", "/v1/secret/metadata/shop?list=true", "", "list", "list", "shop", `"api/"`},
		{"kv metadata get", "GET", "/v1/secret/metadata/shop/db", "", "metadata", "history", "shop/db", `{"data":{"created_time":"2026-01-02T03:04:05Z","current_version":2,"versions":{"1":{"created_time":"2026-01-02T03:04:05Z","deletion_time":"2026-01-02T03:04:05Z","destroyed":false},"2":{"created_time":"2026-01-02T03:04:05Z","deletion_time":"","destroyed":false}}}}`},
		{"token capabilities", "POST", "/v1/sys/capabilities-self", self, "capabilities-self", "capabilities", "secret/data/shop/db", `{"data":{"capabilities":["read"],"secret/data/shop/db":["read"]}}`},
		{"write capabilities", "PUT", "/v1/sys/capabilities-self", `{"paths":["a","b"]}`, "capabilities-self", "capabilities", "a b", `{"data":{"a":["read"],"b":["read"]}}`},
		{"kv put -cas=0", "PUT", "/v1/secret/data/shop/db", "{}", "write", "write", "shop/db", `{"data":{"got":"{}"}}`},
		{"direct write", "POST", "/v1/secret/data/" + deep, "{}", "write", "write", deep, `"got"`},
		{"largest write", "PUT", "/v1/secret/data/shop/db", strings.Repeat("a", 64<<10), "write", "write", "shop/db", `a"}`},
		{"kv delete -versions", "PUT", "/v1/secret/delete/shop/db", "{}", "delete", "delete", "shop/db", ""},
		{"kv undelete", "PUT", "/v1/secret/undelete/shop/db", "{}", "undelete", "undelete", "shop/db", ""},
		{"write transit encrypt", "PUT", "/v1/transit/encrypt/orders", "{}", "encrypt", "encrypt", "orders", `"got"`},
		{"write transit decrypt", "PUT", "/v1/transit/decrypt/orders", "{}", "decrypt", "decrypt", "orders", `"got"`},
		{"token revoke -self", "PUT", "/v1/auth/token/revoke-self", "", "revoke-self", "revoke", "", ""},
		{"deepest path", "GET", "/v1/secret/metadata/" + deep, "", "metadata", "history", deep, `"current_version":2`},
		{"deepest mount path", "GET", "/v1/sys/internal/ui/mounts/secret/data/" + deep, "", "mount", "lookup", "", `"version":"2"`},

		{name: "too deep", method: "GET", uri: "/v1/secret/metadata/a/" + deep},
		{name: "mount too deep", method: "GET", uri: "/v1/sys/internal/ui/mounts/secret/a/" + deep},
		{name: "account login by GET", method: "GET", uri: "/v1/auth/kubernetes/login"},
		{name: "account login on another mount", method: "PUT", uri: "/v1/auth/kubernetes-2/login", body: nativeAccount},
		{name: "account mount config", method: "PUT", uri: "/v1/auth/kubernetes/config", body: `{}`},
		{name: "account role", method: "GET", uri: "/v1/auth/kubernetes/role/333333333333333333333333"},
		{name: "sign-in by GET", method: "GET", uri: "/v1/auth/oidc/oidc/auth_url"},
		{name: "sign-in on another mount", method: "PUT", uri: "/v1/auth/oidc-2/oidc/auth_url", body: `{}`},
		{name: "callback without an answer", method: "GET", uri: "/v1/auth/oidc/oidc/callback"},
		{name: "callback by a form", method: "POST", uri: "/v1/auth/oidc/oidc/callback", body: "{}"},
		{name: "namespace in the state", method: "GET", uri: "/v1/auth/oidc/oidc/callback?state=st_x,ns=" + nativeTestNS + "&code=a"},
		{name: "sign-in poll", method: "PUT", uri: "/v1/auth/oidc/oidc/poll", body: `{}`},
		{name: "sign-in config", method: "GET", uri: "/v1/auth/oidc/config"},
		{name: "sign-in role", method: "PUT", uri: "/v1/auth/oidc/role/reader", body: `{}`},
		{name: "renew", method: "PUT", uri: "/v1/auth/token/renew-self", body: `{}`},
		{name: "lookup of another token", method: "POST", uri: "/v1/auth/token/lookup", body: `{"token":"other"}`},
		{name: "revoke another token", method: "PUT", uri: "/v1/auth/token/revoke", body: `{"token":"other"}`},
		{name: "revoke by GET", method: "GET", uri: "/v1/auth/token/revoke-self"},
		{name: "token create", method: "POST", uri: "/v1/auth/token/create", body: `{}`},
		{name: "capabilities of another", method: "POST", uri: "/v1/sys/capabilities", body: `{}`},
		{name: "all mounts", method: "GET", uri: "/v1/sys/internal/ui/mounts"},
		{name: "another mount", method: "GET", uri: "/v1/sys/internal/ui/mounts/transit"},
		{name: "mount prefix", method: "GET", uri: "/v1/sys/internal/ui/mounts/secrets"},
		{name: "mount with a slash", method: "GET", uri: "/v1/sys/internal/ui/mounts/secret/"},
		{name: "namespaces", method: "GET", uri: "/v1/sys/internal/ui/namespaces"},
		{name: "wrapping", method: "PUT", uri: "/v1/sys/wrapping/unwrap", body: `{}`},
		{name: "leases", method: "PUT", uri: "/v1/sys/leases/renew", body: `{}`},
		{name: "health", method: "GET", uri: "/v1/sys/health"},
		{name: "metadata write", method: "PUT", uri: "/v1/secret/metadata/shop/db", body: `{}`},
		{name: "write to a version", method: "PUT", uri: "/v1/secret/data/shop/db?version=1", body: `{}`},
		{name: "write without a path", method: "PUT", uri: "/v1/secret/data/", body: `{}`},
		{name: "write too deep", method: "PUT", uri: "/v1/secret/data/a/" + deep, body: `{}`},
		{name: "patch", method: "PATCH", uri: "/v1/secret/data/shop/db", body: `{}`},
		{name: "delete the latest version", method: "DELETE", uri: "/v1/secret/data/shop/db"},
		{name: "delete by GET", method: "GET", uri: "/v1/secret/delete/shop/db"},
		{name: "destroy", method: "PUT", uri: "/v1/secret/destroy/shop/db", body: `{}`},
		{name: "engine settings", method: "PUT", uri: "/v1/secret/config", body: `{}`},
		{name: "create a key", method: "PUT", uri: "/v1/transit/keys/orders", body: `{}`},
		{name: "rotate a key", method: "PUT", uri: "/v1/transit/keys/orders/rotate", body: `{}`},
		{name: "export a key", method: "GET", uri: "/v1/transit/export/encryption-key/orders"},
		{name: "encrypt below a key", method: "PUT", uri: "/v1/transit/encrypt/orders/other", body: `{}`},
		{name: "forget", method: "DELETE", uri: "/v1/secret/metadata/shop/db"},
		{name: "list false", method: "GET", uri: "/v1/secret/metadata/shop?list=false"},
		{name: "list after", method: "GET", uri: "/v1/secret/metadata/shop?after=a&list=true"},
		{name: "list data", method: "GET", uri: "/v1/secret/data/shop?list=true"},
		{name: "version of another", method: "GET", uri: "/v1/secret/metadata/shop/db?version=1"},
		{name: "version 0", method: "GET", uri: "/v1/secret/data/shop/db?version=0"},
		{name: "traversal", method: "GET", uri: "/v1/secret/metadata/../data"},
		{name: "wildcard", method: "GET", uri: "/v1/secret/metadata/shop/*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, s := nativeRequest()
			r := httptest.NewRequest(tc.method, tc.uri, strings.NewReader(tc.body))
			r.TLS = peer.TLS
			r.Header.Set("X-Vault-Namespace", nativeTestNS+"/")
			r.Header.Set("X-Vault-Request", "true")
			if tc.name == "browser sign-in" {
				r.Header.Set("Content-Type", "application/json; charset=utf-8")
			}
			if tc.route != "login" && !strings.HasPrefix(tc.route, "signin-") {
				r.Header.Set("X-Vault-Token", bearer)
			}
			want := tc.route
			if want == "" {
				want = "refused"
			}
			if got := edgeRoute(t, r); got != want {
				t.Errorf("edge route %s, want %s", got, want)
			}
			if got, _, _ := nativeRoute(r); got != tc.route {
				t.Errorf("portal route %q, want %q", got, tc.route)
			}
			w := httptest.NewRecorder()
			(vaultNativeHandler{s, s}).ServeHTTP(w, r)
			status := map[string]int{"": 404, "read": 404, "revoke-self": 204, "delete": 204, "undelete": 204}[tc.route] // the stub has no secret
			if status == 0 {
				status = 200
			}
			if w.Code != status || w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), tc.answer) || strings.Contains(w.Body.String(), "private-item") {
				t.Error(w.Code, w.Body.String())
			}
			if tc.route == "" && s.calls != 0 || tc.route != "" && (s.calls != 1 || s.op != tc.op || s.path != tc.path) {
				t.Error("dispatched to", s.calls, s.op, s.path)
			}
		})
	}
}

func TestVaultNativeCapabilityBody(t *testing.T) {
	for body, want := range map[string]int{
		`{"path":"a"}`: 1, `{"path":["a","b"]}`: 2, `{"paths":["a"],"path":"b"}`: 1, `{"path":"a","token":"mine"}`: 1,
		`{}`: 0, `{"path":""}`: 0, `{"path":"a","token":"other"}`: 0, `{"path":"a","accessor":"x"}`: 0, `{"path":7}`: 0, `{"path":"a"}{}`: 0,
		`{"paths":["` + strings.Repeat(`a","`, 32) + `a"]}`: 0, `{"path":"` + strings.Repeat("a", 513) + `"}`: 0,
	} {
		if paths, ok := nativeCapabilityPaths(strings.NewReader(body), "mine"); ok != (want > 0) || ok && len(paths) != want {
			t.Errorf("%.40s: %v %v", body, paths, ok)
		}
	}
}

func TestVaultNativeAccountBody(t *testing.T) {
	const role = "333333333333333333333333"
	for body, want := range map[string]bool{
		nativeAccount: true, `{}`: false, `{"role":"` + role + `"}`: false, `{"jwt":"a.b.c"}`: false, nativeAccount + `{}`: false,
		`{"role":"eso","jwt":"a.b.c"}`: false, `{"role":"` + role + `","jwt":"a b"}`: false, `{"role":"` + role + `","jwt":7}`: false, `{"role":"` + role + `","jwt":"a.b.c","token":"x"}`: false,
	} {
		if _, _, ok := nativeAccountToken(strings.NewReader(body)); ok != want {
			t.Error(body, ok)
		}
	}
	r, s := nativeRequest()
	r.RequestURI, r.URL.Path, r.ContentLength = "/v1/auth/kubernetes/login", "/v1/auth/kubernetes/login", nativeAccountBody+1
	w := httptest.NewRecorder()
	(vaultNativeHandler{s, s}).ServeHTTP(w, r)
	if route := edgeRoute(t, r); w.Code != 400 || s.calls != 0 || route != "refused" {
		t.Error("body over the limit", w.Code, s.calls, route)
	}
}

func TestVaultNativeSignInClosed(t *testing.T) {
	const start, callback = "/v1/auth/oidc/oidc/auth_url", "/v1/auth/oidc/oidc/callback?"
	for _, tc := range []struct{ name, uri, body, header, value string }{
		{name: "namespace", uri: callback + "state=st_x&code=a&namespace=" + nativeTestNS},
		{name: "second state", uri: callback + "state=st_x&state=st_y&code=a"},
		{name: "ID token", uri: callback + "state=st_x&code=a&id_token=head.claims.signature"},
		{name: "refused at the issuer", uri: callback + "state=st_x&error=access_denied"},
		{name: "no code", uri: callback + "state=st_x&code="},
		{name: "no state", uri: callback + "code=a"},
		{name: "callback with a token", uri: callback + "state=st_x&code=a", header: "X-Vault-Token", value: "other"},
		{name: "callback of a proxy", uri: callback + "state=st_x&code=a", header: "X-Forwarded-Host", value: "other"},
		{name: "start with a token", uri: start, body: `{"redirect_uri":"x"}`, header: "X-Vault-Token", value: "other"},
		{name: "start without a callback", uri: start, body: `{"role":"reader"}`},
		{name: "start with a namespace", uri: start, body: `{"redirect_uri":"x","namespace":"root"}`},
		{name: "start twice", uri: start, body: `{"redirect_uri":"x"}{}`},
		{name: "long start", uri: start, body: `{"redirect_uri":"` + strings.Repeat("x", 1024) + `"}`},
	} {
		peer, s := nativeRequest()
		method := "GET"
		if tc.body != "" {
			method = "PUT"
		}
		r := httptest.NewRequest(method, tc.uri, strings.NewReader(tc.body))
		r.TLS = peer.TLS
		r.Header.Set("X-Vault-Namespace", nativeTestNS)
		if tc.header != "" {
			r.Header.Set(tc.header, tc.value)
		}
		w := httptest.NewRecorder()
		(vaultNativeHandler{s, s}).ServeHTTP(w, r)
		if w.Code != 400 || s.calls != 0 || w.Body.String() != `{"errors":["request refused"]}` {
			t.Error(tc.name, w.Code, s.calls, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	if nativeError(w, vault.ErrNoNewData); w.Code != 503 || w.Body.String() != `{"errors":["this vault takes no new data at the moment"]}` {
		t.Error("a full Vault", w.Code, w.Body.String())
	}
	peer, s := nativeRequest()
	s.denied = true
	r := httptest.NewRequest("GET", callback+"state=st_x&code=private-code", nil)
	r.TLS = peer.TLS
	r.Header.Set("X-Vault-Namespace", nativeTestNS)
	w = httptest.NewRecorder()
	(vaultNativeHandler{s, s}).ServeHTTP(w, r)
	if w.Code != 403 || strings.Contains(w.Body.String(), "private-code") {
		t.Error("refusal", w.Code, w.Body.String())
	}
}

func TestVaultNativeRejectsHeaderNames(t *testing.T) {
	for _, name := range []string{"Cookie", "cOoKiE", "Authorization", "Upgrade", "Content-Encoding"} {
		for _, values := range [][]string{nil, {""}, {"ignored", "also ignored"}} {
			r, s := nativeRequest()
			r.Header[name] = values
			w := httptest.NewRecorder()
			(vaultNativeHandler{s, s}).ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest || s.calls != 0 || strings.Contains(w.Body.String(), "ignored") {
				t.Errorf("%s (%d values): status %d, calls %d", name, len(values), w.Code, s.calls)
			}
		}
	}
}

func TestVaultNativeClosed(t *testing.T) {
	for _, test := range []string{"unverified", "pin", "duplicate namespace", "wrong namespace", "namespace path", "wrap", "spoof", "authorization", "body", "role duplicate", "url namespace", "encoded", "query", "absolute", "ui", "admin", "token", "chunked", "content type", "body on a lookup", "no token", "large write"} {
		t.Run(test, func(t *testing.T) {
			r, s := nativeRequest()
			switch test {
			case "unverified":
				r.TLS.VerifiedChains = nil
			case "pin":
				s.pin = "other"
			case "duplicate namespace":
				r.Header.Add("X-Vault-Namespace", nativeTestNS)
			case "wrong namespace":
				r.Header.Set("X-Vault-Namespace", "root")
			case "namespace path":
				r.Header.Set("X-Vault-Namespace", nativeTestNS+"//")
			case "wrap":
				r.Header.Set("X-Vault-Wrap-TTL", "60s")
			case "spoof":
				r.Header.Set("X-Proxcloud-Installation", "other")
			case "authorization":
				r.Header.Set("Authorization", "Bearer other")
			case "body":
				r.ContentLength = 10000
			case "role duplicate":
				r.Body = http.NoBody
				r.ContentLength = 0
				if _, _, ok := nativeCredentials(strings.NewReader(strings.Replace(nativeBody, "{", `{"role_id":"aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa",`, 1))); ok {
					t.Fatal("duplicate role accepted")
				}
			case "url namespace":
				r.URL.Path = "/v1/" + nativeTestNS + "/auth/approle/login"
			case "encoded":
				r.URL.RawPath = "/v1/auth/%61pprole/login"
			case "query":
				r.URL.RawQuery = "namespace=root"
			case "absolute":
				r.RequestURI = "https://other/v1/auth/approle/login"
			case "ui":
				r.URL.Path = "/ui/"
			case "admin":
				r.URL.Path = "/api/v1/admin/platform"
			case "token":
				r.Header.Set("X-Vault-Token", "some-token")
			case "content type":
				r.Header.Set("Content-Type", "text/plain")
			case "body on a lookup":
				r.Method, r.URL.Path = "GET", "/v1/auth/token/lookup-self"
				r.Header.Set("X-Vault-Token", "opaque-test-token")
			case "no token":
				r.Method, r.URL.Path, r.ContentLength = "GET", "/v1/auth/token/lookup-self", 0
			case "large write":
				r.Method, r.URL.Path, r.ContentLength = "PUT", "/v1/secret/data/shop/db", nativeChangeBody+1
				r.Header.Set("X-Vault-Token", "opaque-test-token")
				r.RequestURI = r.URL.RequestURI()
				if got := edgeRoute(t, r); got != "refused" {
					t.Error("large write passes the edge")
				}
			case "chunked":
				r.TransferEncoding = []string{"chunked"}
			}
			if test != "absolute" {
				r.RequestURI = r.URL.RequestURI()
			}
			w := httptest.NewRecorder()
			(vaultNativeHandler{s, s}).ServeHTTP(w, r)
			if w.Code < 400 || s.calls != 0 || strings.Contains(w.Body.String(), "aaaa") {
				t.Fatal("unsafe dispatch")
			}
		})
	}
}
