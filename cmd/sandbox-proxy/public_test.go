package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/pkg/certfile"
)

const pubDomain = "pub.test"

// certDir is a directory with a certificate for *.pub.test, as the public proxy's Secret is mounted.
func certDir(t *testing.T) string { return certDirFor(t, "*."+pubDomain) }

func certDirFor(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{name}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(k)
	_ = os.WriteFile(filepath.Join(dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}), 0o600)
	return dir
}

func publicEnv(t *testing.T) map[string]string {
	return map[string]string{"FUNCTION_PUBLIC_DOMAIN": pubDomain, "SANDBOX_TLS_DIR": certDir(t),
		"PROXCLOUD_FUNCTION_WAKE_URL": "http://127.0.0.1:1/internal/functions", "PROXCLOUD_FUNCTION_PUBLIC_WAKE_TOKEN": "public-token"}
}

// runMain runs this binary's main with exactly env, and returns what it wrote and its exit code.
func runMain(t *testing.T, env map[string]string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPublicModeExitsAtStart$")
	cmd.Env = []string{"SANDBOX_PROXY_RUN_MAIN=1"}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

// The public proxy can never start as the private one, nor without what it needs: each of these settings ends the
// process at start with a non-zero code, before it reads the cluster, and says which setting it is.
func TestPublicModeExitsAtStart(t *testing.T) {
	if os.Getenv("SANDBOX_PROXY_RUN_MAIN") == "1" {
		os.Args = os.Args[:1] // serve, as in the pod
		main()
		return
	}
	good := publicEnv(t)
	with := func(k, v string) map[string]string {
		env := maps.Clone(good)
		if env[k] = v; v == "" {
			delete(env, k)
		}
		return env
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		says string
	}{
		"with a sandbox domain":           {with("SANDBOX_DOMAIN", "sbx.test"), "SANDBOX_DOMAIN"},
		"with a function domain":          {with("FUNCTION_DOMAIN", pubDomain), "FUNCTION_DOMAIN"},
		"with the private source list":    {with("FUNCTION_INTERNAL_SOURCES", "10.0.0.0/8"), "FUNCTION_INTERNAL_SOURCES"},
		"with the sandbox wake route":     {with("PROXCLOUD_WAKE_URL", "http://127.0.0.1:1"), "PROXCLOUD_WAKE_URL"},
		"with the sandbox wake token":     {with("PROXCLOUD_WAKE_TOKEN", "sandbox-token"), "PROXCLOUD_WAKE_TOKEN"},
		"with the private proxy's token":  {with("PROXCLOUD_FUNCTION_WAKE_TOKEN", "fn-token"), "PROXCLOUD_FUNCTION_WAKE_TOKEN"},
		"without a certificate":           {with("SANDBOX_TLS_DIR", ""), "SANDBOX_TLS_DIR is required"},
		"with no certificate in its dir":  {with("SANDBOX_TLS_DIR", t.TempDir()), "no certificate in SANDBOX_TLS_DIR"},
		"without its own token":           {with("PROXCLOUD_FUNCTION_PUBLIC_WAKE_TOKEN", ""), "PROXCLOUD_FUNCTION_PUBLIC_WAKE_TOKEN"},
		"without the portal's routes":     {with("PROXCLOUD_FUNCTION_WAKE_URL", ""), "PROXCLOUD_FUNCTION_WAKE_URL"},
		"a rate limit that does not read": {with("FUNCTION_PUBLIC_RATE_LIMIT", "fast"), "FUNCTION_PUBLIC_RATE_LIMIT"},
		"a rate limit of none":            {with("FUNCTION_PUBLIC_RATE_LIMIT", "0/40"), "FUNCTION_PUBLIC_RATE_LIMIT"},
		"no replica":                      {with("FUNCTION_PUBLIC_REPLICAS", "0"), "FUNCTION_PUBLIC_REPLICAS"},
		"a body cap with a unit":          {with("FUNCTION_PUBLIC_MAX_BODY_BYTES", "32MiB"), "FUNCTION_PUBLIC_MAX_BODY_BYTES"},
		"a negative connection cap":       {with("FUNCTION_PUBLIC_MAX_CONNECTIONS", "-1"), "FUNCTION_PUBLIC_MAX_CONNECTIONS"},
	} {
		t.Run(name, func(t *testing.T) {
			out, code := runMain(t, tc.env)
			if code == 0 || !strings.Contains(out, "FUNCTION_PUBLIC_DOMAIN: ") || !strings.Contains(out, tc.says) {
				t.Errorf("exit code %d, output %s; want a non-zero exit that names %s", code, out, tc.says)
			}
		})
	}
	// The control: the same settings without a mistake pass the mode's checks, and the process goes on to the cluster
	// client, which it has not outside a cluster.
	if out, code := runMain(t, good); code == 0 || strings.Contains(out, "FUNCTION_PUBLIC_DOMAIN: ") {
		t.Fatalf("the good settings: exit code %d, output %s; want them past the mode's checks", code, out)
	}
}

// What the public mode reads, and that without FUNCTION_PUBLIC_DOMAIN there is no public mode.
func TestPublicModeSettings(t *testing.T) {
	env := publicEnv(t)
	env["FUNCTION_PUBLIC_DOMAIN"] = "PUB.test."
	env["FUNCTION_PUBLIC_RATE_LIMIT"] = "5/10"
	env["FUNCTION_PUBLIC_REPLICAS"] = "2"
	env["FUNCTION_PUBLIC_MAX_BODY_BYTES"] = "1024"
	env["FUNCTION_PUBLIC_MAX_CONNECTIONS"] = "7"
	domain, pub, err := publicMode(func(k string) string { return env[k] })
	if err != nil || domain != pubDomain || pub.RateLimit != (sandbox.RateLimit{RPS: 5, Burst: 10}) || pub.Replicas != 2 ||
		pub.MaxBodyBytes != 1024 || pub.MaxConnections != 7 || pub.ResponseHeaderTimeout != time.Minute {
		t.Fatalf("%q %+v %v", domain, pub, err)
	}
	domain, pub, err = publicMode(func(k string) string { return publicEnv(t)[k] })
	if err != nil || pub.RateLimit != sandbox.DefaultPublicRateLimit || pub.Replicas != 1 || pub.MaxBodyBytes != 32<<20 || pub.MaxConnections != 1000 {
		t.Fatalf("defaults: %q %+v %v", domain, pub, err)
	}
	private := map[string]string{"SANDBOX_DOMAIN": "sbx.test", "PROXCLOUD_FUNCTION_PUBLIC_WAKE_TOKEN": "public-token"}
	if domain, pub, err := publicMode(func(k string) string { return private[k] }); domain != "" || pub != nil || err != nil {
		t.Fatalf("without FUNCTION_PUBLIC_DOMAIN: %q %+v %v", domain, pub, err)
	}
}

// publicCluster has one function with the public mark and one without, each with one pod on this host. It records the
// selectors it is listed with.
type publicCluster struct {
	fnPort string
	mu     sync.Mutex
	asked  []string
	pods   []string // the selectors of the pod lists

	snapshot []byte   // of the custom domains
	secrets  []string // the Secrets that were read
}

func (c *publicCluster) ListCRsAllNamespaces(_ context.Context, _, _, _, sel string) ([]map[string]any, error) {
	c.mu.Lock()
	c.asked = append(c.asked, sel)
	c.mu.Unlock()
	dep := func(id, host string, public bool) map[string]any {
		labels := map[string]any{"proxcloud.io/function-host": host}
		if public {
			labels["proxcloud.io/function-exposure"] = "public"
		}
		return map[string]any{"metadata": map[string]any{"name": id, "namespace": "fn-p1", "labels": labels,
			"annotations": map[string]any{"proxcloud.io/function-port": c.fnPort, "proxcloud.io/function-auth-sha256": "none"}}}
	}
	all := []map[string]any{dep("fn-00000000000000aa", "app-0a0a0a", true), dep("fn-00000000000000bb", "other-0b0b0b", false)}
	if strings.Contains(sel, "proxcloud.io/function-exposure=public") {
		all = all[:1]
	}
	return all, nil
}

func (c *publicCluster) ListPods(_ context.Context, _, sel string) ([]map[string]any, error) {
	c.mu.Lock()
	c.pods = append(c.pods, sel)
	c.mu.Unlock()
	return []map[string]any{readyPod(map[string]any{})}, nil
}

func (c *publicCluster) GetSecretData(_ context.Context, ns, name string) (map[string][]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secrets = append(c.secrets, ns+"/"+name)
	return map[string][]byte{"snapshot.json": c.snapshot}, nil
}

// The public proxy's handler: a function host with the mark under the public zone is served, one without the mark and
// a sandbox host get the 404 of a host nobody has, the cluster is listed for marked functions only, and the portal is
// called with the public proxy's own token.
func TestPublicHandler(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
	}))
	defer api.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("up")) }))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	env := publicEnv(t)
	env["PROXCLOUD_FUNCTION_WAKE_URL"] = api.URL + "/internal/functions"
	domain, pub, err := publicMode(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	c := &publicCluster{fnPort: u.Port()}
	h, drain := publicHandler(domain, pub, func(k string) string { return env[k] }, c, slog.New(slog.DiscardHandler))
	if got := answer(h, "app-0a0a0a."+pubDomain); got != "200 up" {
		t.Errorf("a function with the mark: %s", got)
	}
	unknown := `404 {"code":404,"message":"The function was not found"}`
	for _, host := range []string{"other-0b0b0b." + pubDomain, u.Port() + "-sbx-12345678." + pubDomain, "app-0a0a0a.sbx.test", "sandbox." + pubDomain} {
		if got := answer(h, host); got != unknown {
			t.Errorf("%s: %s, want %s", host, got, unknown)
		}
	}
	drain()
	mu.Lock()
	defer mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.secrets) != 0 {
		t.Errorf("read the Secrets %v without FUNCTION_DOMAIN_SNAPSHOT_NAMESPACE", c.secrets)
	}
	for _, sel := range c.asked {
		if sel != "app.kubernetes.io/managed-by=proxcloud,proxcloud.io/function-exposure=public" {
			t.Errorf("listed with %q", sel)
		}
	}
	for _, sel := range c.pods {
		if sel != "proxcloud.io/function-id=fn-00000000000000aa,proxcloud.io/function-exposure=public" {
			t.Errorf("pods listed with %q, want only the ones with the mark", sel)
		}
	}
	if len(calls) == 0 {
		t.Fatal("no activity report reached the portal")
	}
	for _, call := range calls {
		if call != "/internal/functions/activity Bearer public-token" {
			t.Errorf("portal call %q, want the function routes with the public proxy's token", call)
		}
	}
}

// With FUNCTION_DOMAIN_SNAPSHOT_NAMESPACE the public proxy serves the custom domains of the Secret there, each with its
// own certificate, next to the hosts of its zone, which need none of it.
func TestPublicModeCustomDomains(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) }))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	const host = "api.shop.test"
	dir := certDirFor(t, host)
	crt, _ := os.ReadFile(filepath.Join(dir, "tls.crt"))
	key, _ := os.ReadFile(filepath.Join(dir, "tls.key"))
	until := time.Now().Add(10 * time.Minute)
	raw, _ := json.Marshal(function.DomainSnapshot{Version: 1, ExpiresAt: until, Entries: []function.DomainEntry{{Hostname: host,
		BindingID: "b1", FunctionID: "fn-00000000000000aa", ProjectID: "p1", Label: "app-0a0a0a", ProofUntil: until, Chain: string(crt), Key: string(key)}}})
	env := publicEnv(t)
	env["FUNCTION_DOMAIN_SNAPSHOT_NAMESPACE"] = "sandbox-system"
	get := func(k string) string { return env[k] }
	domain, pub, err := publicMode(get)
	if err != nil {
		t.Fatal(err)
	}
	wildcard, err := certfile.Files(filepath.Join(env["SANDBOX_TLS_DIR"], "tls.crt"), filepath.Join(env["SANDBOX_TLS_DIR"], "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	c := &publicCluster{fnPort: u.Port(), snapshot: raw}
	h, drain := publicHandler(domain, pub, get, c, slog.New(slog.DiscardHandler))
	defer drain()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := newProxyServer(pub)
	s.Handler, s.TLSConfig = h, tlsConfig(pub, wildcard)
	go func() { _ = serveOn(s, ln, 0) }()
	defer func() { _ = s.Close() }()

	roots := x509.NewCertPool()
	wild, _ := os.ReadFile(filepath.Join(env["SANDBOX_TLS_DIR"], "tls.crt"))
	roots.AppendCertsFromPEM(crt)
	roots.AppendCertsFromPEM(wild)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", ln.Addr().String())
		}}}
	call := func(host string) (string, error) {
		res, err := client.Get("https://" + host + "/")
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		return fmt.Sprint(res.StatusCode, " ", string(b)), err
	}
	if got, err := call("app-0a0a0a." + pubDomain); err != nil || got != "200 app-0a0a0a."+pubDomain {
		t.Fatalf("the function's own host: %s %v", got, err)
	}
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) { // the first read runs beside the listener
		got, err := call(host)
		if err == nil && got == "200 "+host {
			break
		}
		if time.Since(start) > 4*time.Second {
			t.Fatalf("the custom domain: %s %v", got, err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.secrets[0] != "sandbox-system/sandbox-function-domains" {
		t.Fatalf("read %v", c.secrets)
	}
}

// The connection cap per replica: connections above it wait, unaccepted, start nothing in the process and are served
// once a connection ends.
func TestPublicConnectionCap(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var holding atomic.Int32
	release := make(chan struct{})
	s := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" {
			holding.Add(1)
			<-release
		}
		_, _ = io.WriteString(w, "ok")
	})}
	go func() { _ = serveOn(s, ln, 2) }()
	t.Cleanup(func() { _ = s.Close() })
	send := func(path string) net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
		return c
	}
	read := func(c net.Conn, within time.Duration) (string, error) {
		_ = c.SetReadDeadline(time.Now().Add(within))
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		return string(b), err
	}
	held := []net.Conn{send("/hold"), send("/hold")}
	for holding.Load() != 2 {
		time.Sleep(5 * time.Millisecond)
	}
	before := runtime.NumGoroutine()
	var waiting []net.Conn
	for range 50 {
		waiting = append(waiting, send("/"))
	}
	time.Sleep(200 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("50 connections above the cap started %d goroutines", after-before)
	}
	if _, err := read(waiting[0], 200*time.Millisecond); err == nil {
		t.Fatal("a connection above the cap was served while the cap was taken")
	}
	close(release)
	for _, c := range held {
		if body, err := read(c, 5*time.Second); err != nil || body != "ok" {
			t.Fatalf("a held request: %q %v", body, err)
		}
		_ = c.Close()
	}
	for i, c := range waiting {
		body, err := read(c, 5*time.Second)
		if err != nil || body != "ok" {
			t.Fatalf("waiting connection %d after the cap freed: %q %v", i, body, err)
		}
		_ = c.Close()
	}
}

// Headers above the limit are refused before the handler sees the request.
func TestProxyHeaderLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var reached atomic.Int64
	s := newProxyServer(nil)
	s.Handler = counted(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }), new(atomic.Int64))
	go func() { _ = serveOn(s, ln, 0) }()
	defer func() { _ = s.Close() }()
	for size, want := range map[int]int{32 << 10: http.StatusOK, 128 << 10: http.StatusRequestHeaderFieldsTooLarge} {
		reached.Store(0)
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String(), nil)
		req.Header.Set("X-Long", strings.Repeat("a", size))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want || (reached.Load() == 1) != (want == http.StatusOK) {
			t.Errorf("%d bytes: %d, handler reached %d times", size, res.StatusCode, reached.Load())
		}
	}
}
