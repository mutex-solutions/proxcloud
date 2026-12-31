package vault

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	host    = "vault.test.invalid"
	project = "0123456789abcdef01234567"
)

// Ephemeral CA and leaf pairs. Dial only the loopback listener; .invalid must
// never be resolved. No external CA, credentials, server or fixture files.
type testPKI struct {
	ca, clientCert, clientKey []byte
	server                    tls.Certificate
}

func pki(t *testing.T) testPKI {
	t.Helper()
	issue := func(serial int64, parent *x509.Certificate, signer ed25519.PrivateKey, usage x509.ExtKeyUsage) (*x509.Certificate, ed25519.PrivateKey, []byte, []byte) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := &x509.Certificate{
			SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true,
		}
		if parent == nil {
			cert.IsCA = true
			cert.KeyUsage |= x509.KeyUsageCertSign
			parent, signer = cert, priv
		} else {
			cert.ExtKeyUsage = []x509.ExtKeyUsage{usage}
			if usage == x509.ExtKeyUsageServerAuth {
				cert.DNSNames = []string{host}
			}
		}
		der, err := x509.CreateCertificate(rand.Reader, cert, parent, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		key, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		return cert, priv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
	}
	root, key, ca, _ := issue(1, nil, nil, 0)
	_, _, serverCert, serverKey := issue(2, root, key, x509.ExtKeyUsageServerAuth)
	server, err := tls.X509KeyPair(serverCert, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	_, _, cert, priv := issue(3, root, key, x509.ExtKeyUsageClientAuth)
	return testPKI{ca, cert, priv, server}
}

func (p testPKI) serve(t *testing.T, h http.HandlerFunc) netip.AddrPort {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(p.ca)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host+":9445" || r.TLS.ServerName != host || len(r.TLS.VerifiedChains) == 0 {
			t.Error("unexpected Host, SNI or missing client verification")
		}
		h(w, r)
	}))
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.TLS = &tls.Config{Certificates: []tls.Certificate{p.server}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	s.StartTLS()
	t.Cleanup(s.Close)
	return netip.MustParseAddrPort(s.Listener.Addr().String())
}

func fake(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	p := pki(t)
	c, err := newClient(host, p.serve(t, h), p.ca, p.clientCert, p.clientKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func TestEndpointTrust(t *testing.T) {
	p, other := pki(t), pki(t)
	endpoint := p.serve(t, func(http.ResponseWriter, *http.Request) { t.Error("untrusted request reached server") })
	for _, bad := range []string{"https://vault.example", "a.b/", "a.b:443", "a@b.c", "a.b?x", "1.2.3.4", "a..c", "a.b\n"} {
		if _, err := New(bad, endpoint.Addr(), p.ca, p.clientCert, p.clientKey); err != ErrInvalid {
			t.Error("invalid host accepted")
		}
	}
	if _, err := New(host, endpoint.Addr(), p.ca, p.clientCert, nil); err != ErrInvalid {
		t.Error("missing key accepted")
	}
	for _, tc := range []struct {
		host          string
		ca, cert, key []byte
	}{
		{"other.invalid", p.ca, p.clientCert, p.clientKey}, {host, other.ca, p.clientCert, p.clientKey}, {host, p.ca, other.clientCert, other.clientKey},
	} {
		c, err := newClient(tc.host, endpoint, tc.ca, tc.cert, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.call(t.Context(), "GET", "sys/namespaces/test", "", "fixture", nil, nil); err != ErrUnavailable {
			t.Error("trust failure not sanitized")
		}
		c.CloseIdleConnections()
	}
}

func TestNamespaceLifecycleAndConcurrentCAS(t *testing.T) {
	intent, err := NewIntent(project, "region-a")
	if err != nil {
		t.Fatal(err)
	}
	next, err := NewIntent(project, "region-a")
	if err != nil || next.Path == intent.Path {
		t.Fatal("generation reused")
	}
	var mu sync.Mutex
	var metadata map[string]string
	var versions []map[string]string
	var writes atomic.Int32
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/sys/namespaces/" + intent.Path:
			if len(r.Header.Values("X-Vault-Namespace")) != 0 || r.Header.Get("X-Vault-Token") != "control" {
				t.Error("wrong control credentials")
			}
			if r.Method == "POST" {
				if metadata != nil {
					t.Error("rewrote existing namespace")
				}
				var in identity
				if json.NewDecoder(r.Body).Decode(&in) != nil {
					t.Error("bad create request")
				}
				metadata = in.Metadata
				json.NewEncoder(w).Encode(map[string]any{"data": identity{ID: "5q39x", Path: intent.Path + "/", Metadata: metadata}})
				return
			}
			if r.Method != "GET" {
				t.Error("wrong namespace verb")
			}
			if metadata == nil {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"data": identity{ID: "5q39x", Path: intent.Path + "/", Metadata: metadata}})
		case "/v1/secret/data/shop/db":
			if len(r.Header.Values("X-Vault-Namespace")) != 1 || r.Header.Get("X-Vault-Namespace") != intent.Path || r.Header.Get("X-Vault-Token") != "child" {
				t.Error("wrong child credentials")
			}
			if r.Method == "GET" {
				if r.URL.RawQuery != "version=1" {
					t.Error("wrong history query")
				}
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"metadata": map[string]int{"version": 1}, "data": versions[0]}})
				return
			}
			writes.Add(1)
			var in struct {
				Data    map[string]string
				Options struct{ CAS *int }
			}
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&in) != nil || in.Options.CAS == nil {
				t.Error("missing CAS")
				w.WriteHeader(400)
				return
			}
			if *in.Options.CAS != len(versions) {
				w.WriteHeader(400)
				io.WriteString(w, `{"errors":["check-and-set parameter did not match the current version"]}`)
				return
			}
			versions = append(versions, in.Data)
			fmt.Fprintf(w, `{"data":{"version":%d}}`, len(versions))
		default:
			t.Error("unexpected endpoint")
			w.WriteHeader(404)
		}
	})
	ctx := t.Context()
	b, err := c.ReconcileNamespace(ctx, "control", intent)
	if err != nil || b.ID != "5q39x" {
		t.Fatal("create and readback failed", err)
	}
	if got, err := c.ReconcileNamespace(ctx, "control", intent); err != nil || got != b {
		t.Fatal("did not reconcile the original namespace", err)
	}
	ns, err := c.VerifyNamespace(ctx, "control", b)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := ns.Write(ctx, "child", "shop/db", 0, map[string]string{"user": "fixture-value"}); err != nil || v != 1 {
		t.Fatal("create failed", err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := ns.Write(ctx, "child", "shop/db", 1, map[string]string{"user": "replacement"})
			results <- err
		}()
	}
	a, z := <-results, <-results
	if !(a == nil && z == ErrConflict || a == ErrConflict && z == nil) {
		t.Fatal("expected one CAS winner")
	}
	s, err := ns.Read(ctx, "child", "shop/db", 1)
	if err != nil || s.Reveal()["user"] != "fixture-value" {
		t.Fatal("read failed", err)
	}
	data, _ := json.Marshal(s)
	if strings.Contains(fmt.Sprintf("%v %+v %#v %s", s, s, s, data), "fixture-value") {
		t.Error("secret printed")
	}
	if v, err := ns.Restore(ctx, "child", "shop/db", 1, 2); err != nil || v != 3 {
		t.Fatal("restore failed", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if writes.Load() != 4 || versions[2]["user"] != "fixture-value" {
		t.Error("retried write or wrong restore")
	}
}

func TestNamespaceMismatch(t *testing.T) {
	i, _ := NewIntent(project, "s1")
	b := Binding{i, "right"}
	for _, id := range []identity{
		{ID: "other", Path: i.Path + "/", Metadata: map[string]string{"pc_project": project, "pc_service": "s1"}},
		{ID: "right", Path: i.Path + "/child/", Metadata: map[string]string{"pc_project": project, "pc_service": "s1"}},
		{ID: "right", Path: i.Path + "/", Metadata: map[string]string{"pc_project": project, "pc_service": "s2"}},
		{ID: "right", Path: i.Path + "/"},
		{ID: "right", Path: i.Path + "/", Metadata: map[string]string{"pc_project": project, "pc_service": "s1"}, Locked: true},
		{ID: "right", Path: i.Path + "/", Metadata: map[string]string{"pc_project": project, "pc_service": "s1"}, Tainted: true},
	} {
		c := fake(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" {
				t.Error("unexpected mutation")
			}
			json.NewEncoder(w).Encode(id)
		})
		if _, err := c.VerifyNamespace(t.Context(), "control", b); err != ErrIdentity {
			t.Error("foreign namespace accepted")
		}
	}
}

func TestSanitizedFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{307, "", ErrUnavailable}, {403, "", ErrDenied}, {404, "", ErrNotFound}, {429, "", ErrRateLimited},
		{500, "", ErrUnavailable}, {400, "", ErrInvalid}, {200, strings.Repeat(" ", maxResponse+1), ErrUnavailable},
		{200, `{"data":{"metadata":{"version":2},"data":{"user":null}}}`, ErrUnavailable},
		{200, `{"data":{"metadata":{"version":3},"data":{"user":"wrong-version"}}}`, ErrUnavailable},
	} {
		var calls atomic.Int32
		c := fake(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Location", "/redirect")
			w.WriteHeader(tc.status)
			if tc.body == "" {
				io.WriteString(w, `{"errors":["private-diagnostic"]}`)
			} else {
				io.WriteString(w, tc.body)
			}
		})
		s, err := (Namespace{c, "verified"}).Read(t.Context(), "child", "private-path", 2)
		if err != tc.want || s.Reveal() != nil || calls.Load() != 1 {
			t.Errorf("unexpected result for status %d", tc.status)
		}
	}
}

func TestInvalidInputsNeverReachBackend(t *testing.T) {
	c := fake(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid request reached server") })
	n := Namespace{c, "verified"}
	for _, path := range []string{"", "/a", "a/", "a//b", "..", "a/../b", "a/%2f", "a?x=y", "a#b", "a\\b", "a\x00", "a/*", "a/+", "a/\"", "a/b/c/d/e/f/g/h/i", strings.Repeat("a", 65)} {
		if _, err := n.Read(t.Context(), "child", path, 0); err != ErrInvalid {
			t.Error("accepted malformed path")
		}
	}
	tooMany := map[string]string{}
	for i := range 65 {
		tooMany[fmt.Sprint(i)] = ""
	}
	for _, fields := range []map[string]string{nil, {}, tooMany, {"bad/name": ""}, {"name": "\xff"}, {"name": strings.Repeat("a", 32768)}, {"name": strings.Repeat("\n", 16384)}} {
		if _, err := n.Write(t.Context(), "child", "valid", 0, fields); err != ErrInvalid {
			t.Error("accepted invalid fields")
		}
	}
	if _, err := n.Read(t.Context(), "child\n", "valid", 0); err != ErrInvalid {
		t.Error("accepted bad token")
	}
	if _, err := (Namespace{}).Read(t.Context(), "child", "valid", 0); err != ErrInvalid {
		t.Error("accepted empty scope")
	}
	i, _ := NewIntent(project, "s1")
	i.Path += "/nested"
	if _, err := c.ReconcileNamespace(t.Context(), "control", i); err != ErrInvalid {
		t.Error("accepted bad intent")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := n.Read(ctx, "child", "valid", 0); err != ErrUnavailable {
		t.Error("cancellation not sanitized")
	}
}
