package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const nativeTestNS = "p-111111111111111111111111-222222222222222222222222"
const nativeBody = `{"role_id":"aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa","secret_id":"bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"}`

type nativeStub struct {
	pin             string
	calls           int
	readToken, path string
	version         uint64
	denied          bool
}

func (s *nativeStub) VaultEdgeIdentity(_ context.Context, id, pin string) error {
	if id != "pi-0123abcd" || s.pin != pin {
		return vault.ErrDenied
	}
	return nil
}
func (s *nativeStub) VaultAppNativeLogin(_ context.Context, id, ns, role, secret string) (string, int, error) {
	s.calls++
	if s.denied || id != "pi-0123abcd" || ns != nativeTestNS {
		return "", 0, vault.ErrDenied
	}
	return "opaque-test-token", 300, nil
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
	for _, test := range []string{"unverified", "pin", "duplicate namespace", "wrong namespace", "wrap", "spoof", "authorization", "body", "role duplicate", "url namespace", "encoded", "query", "absolute", "ui", "admin", "token", "chunked"} {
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
