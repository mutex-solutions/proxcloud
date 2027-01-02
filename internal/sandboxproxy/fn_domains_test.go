package sandboxproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const fnCustom = "api.shop.test" // a custom domain of fnA

// fnCert is a self-signed certificate for name that ends at until.
func fnCert(t *testing.T, name string, until time.Time) (chain, key string) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tpl := &x509.Certificate{SerialNumber: serial, NotBefore: time.Now().Add(-time.Hour), NotAfter: until, DNSNames: []string{name}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))
}

// fnDomainEntry is host as a custom domain of fnA, binding "b1", proved for ten minutes.
func fnDomainEntry(t *testing.T, host string) function.DomainEntry {
	chain, key := fnCert(t, host, time.Now().Add(time.Hour))
	return function.DomainEntry{Hostname: host, BindingID: "b1", FunctionID: fnA, ProjectID: "p1", Label: fnHostA,
		ProofUntil: time.Now().Add(10 * time.Minute), Chain: chain, Key: key}
}

func snapshot(until time.Time, entries ...function.DomainEntry) []byte {
	raw, _ := json.Marshal(function.DomainSnapshot{Version: 1, ExpiresAt: until, Entries: entries})
	return raw
}

// publish loads entries into d as a snapshot of ten minutes.
func publish(t *testing.T, d *FnDomains, entries ...function.DomainEntry) {
	t.Helper()
	if err := d.load(snapshot(time.Now().Add(10*time.Minute), entries...)); err != nil {
		t.Fatal(err)
	}
}

// domainServer is the public proxy with custom domains behind its TLS listener.
func domainServer(t *testing.T, lookup FnLookup, pods FnPods, wk *Waker) (addr string, d *FnDomains, act *Activity) {
	t.Helper()
	pub := NewFnPublic()
	d = NewFnDomains(fnPub, "sandbox-system")
	pub.Domains = d
	act = NewActivity()
	chain, key := fnCert(t, "*."+fnPub, time.Now().Add(time.Hour))
	wild, err := tls.X509KeyPair([]byte(chain), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{ReadHeaderTimeout: 5 * time.Second, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0), ConnContext: ConnContext,
		Handler:   PublicFunctionHandler(fnPub, pub, lookup, pods, wk, act, quiet),
		TLSConfig: d.TLSConfig(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &wild, nil })}
	go func() { _ = s.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = s.Close() })
	return ln.Addr().String(), d, act
}

// sniClient opens its connections to addr for the name sni, whatever host is asked for.
func sniClient(addr, sni string, h2 bool) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{ForceAttemptHTTP2: h2,
		TLSClientConfig: &tls.Config{ServerName: sni, InsecureSkipVerify: true}, // the test looks at the certificate itself
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", addr)
		}}}
}

func callHost(t *testing.T, c *http.Client, host, path string, hdr map[string]string) (int, string, *http.Response) {
	t.Helper()
	req, _ := http.NewRequest("GET", "https://"+host+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s: %v", host, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res
}

// The listener's certificates: a custom domain's own for exactly its name, the wildcard for one label under the zone,
// and no handshake for any other name, for none and for a custom domain that has ended. No session is resumed.
func TestFnDomainCertificates(t *testing.T) {
	addr, d, _ := domainServer(t, nil, nil, nil)
	dial := func(sni string, cache tls.ClientSessionCache) (string, bool, error) {
		c, err := tls.Dial("tcp", addr, &tls.Config{ServerName: sni, InsecureSkipVerify: true, ClientSessionCache: cache})
		if err != nil {
			return "", false, err
		}
		defer c.Close()
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: nobody.test\r\nConnection: close\r\n\r\n")
		_, _ = io.ReadAll(c) // a TLS 1.3 ticket comes after the handshake
		s := c.ConnectionState()
		return s.PeerCertificates[0].DNSNames[0], s.DidResume, nil
	}
	native := fnHostA + "." + fnPub
	if name, _, err := dial(native, nil); err != nil || name != "*."+fnPub {
		t.Fatalf("a native host before any snapshot: %s %v", name, err)
	}
	if _, _, err := dial(fnCustom, nil); err == nil {
		t.Fatal("a custom domain had a certificate before any snapshot")
	}
	ended, dead := fnDomainEntry(t, "ended.shop.test"), fnDomainEntry(t, "dead.shop.test")
	ended.ProofUntil = time.Now().Add(-time.Second)
	dead.Chain, dead.Key = fnCert(t, dead.Hostname, time.Now().Add(-time.Second))
	publish(t, d, fnDomainEntry(t, fnCustom), ended, dead)
	for sni, want := range map[string]string{native: "*." + fnPub, fnCustom: fnCustom, "API.Shop.test": fnCustom} {
		cache := tls.NewLRUClientSessionCache(4)
		for range 2 {
			if name, resumed, err := dial(sni, cache); err != nil || name != want || resumed {
				t.Errorf("%s: certificate of %s, resumed %v, %v; want %s", sni, name, resumed, err, want)
			}
		}
	}
	for _, sni := range []string{"", fnPub, "a." + native, "x." + fnCustom, "shop.test", "other.test", "ended.shop.test", "dead.shop.test"} {
		if name, _, err := dial(sni, nil); err == nil {
			t.Errorf("SNI %q got the certificate of %s", sni, name)
		}
	}
}

// A custom domain is the function's own public host by another name: the same token, which is stripped, the same bucket,
// and the instance sees the name the caller used. The request's host must be the connection's, over HTTP/2 too.
func TestFnDomainServedAsTheFunction(t *testing.T) {
	const token = "the-callers-token"
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s %s|%s|%s", r.Method, r.Host, r.URL, r.Header.Get(fnTokenHeader), r.Header.Get("X-Forwarded-Host"))
	}))
	api, _, _ := wakeAPI(t, 200, 0, nil)
	var lookups atomic.Int32
	addr, d, _ := domainServer(t, withAuth(fnPublicLookup(port, 1, 4, &lookups), hashOf(token)), fnLocal, NewWaker(api.URL, "tok"))
	publish(t, d, fnDomainEntry(t, fnCustom))
	native, with := fnHostA+"."+fnPub, map[string]string{fnTokenHeader: token, "X-Forwarded-Host": "evil.test"}
	for _, h2 := range []bool{false, true} {
		c, n := sniClient(addr, fnCustom, h2), sniClient(addr, native, h2)
		code, body, res := callHost(t, c, fnCustom, "/a/b?q=1", with)
		if want := "GET " + fnCustom + " /a/b?q=1||" + fnCustom; code != 200 || body != want || (res.ProtoMajor == 2) != h2 {
			t.Fatalf("HTTP/2 %v: %s %d %s, want %s", h2, res.Proto, code, body, want)
		}
		if code, _, _ := callHost(t, c, fnCustom, "/", nil); code != 401 {
			t.Errorf("HTTP/2 %v: without the token: %d", h2, code)
		}
		if code, _, _ := callHost(t, n, fnHostB+"."+fnPub, "/", nil); code != 404 { // the zone's hosts share a certificate
			t.Errorf("HTTP/2 %v: another host of the zone on a native connection: %d", h2, code)
		}
		for _, wrong := range []struct {
			c    *http.Client
			host string
		}{{c, native}, {c, "other.shop.test"}, {n, fnCustom}, {n, "other.test"}} {
			if code, _, _ := callHost(t, wrong.c, wrong.host, "/", with); code != 421 {
				t.Errorf("HTTP/2 %v: host %s on a connection for another name: %d, want 421", h2, wrong.host, code)
			}
		}
	}
	// Two of the burst of 4 are spent through the custom domain. The function's own host gets what is left.
	n, codes := sniClient(addr, native, false), map[int]int{}
	start := time.Now()
	for range 8 {
		code, _, _ := callHost(t, n, native, "/", with)
		codes[code]++
	}
	if most := 2 + int(time.Since(start).Seconds()) + 2; codes[200] < 2 || codes[200] > most || codes[429] != 8-codes[200] {
		t.Fatalf("the function's own host after the custom domain: %v, want at most %d served", codes, most)
	}
}

// A custom domain serves the function it names in its project's namespace, marked public, and no other that has the
// label: the rest is a host nobody has, and costs no wake and no activity.
func TestFnDomainWrongFunction(t *testing.T) {
	api, wakes, _ := wakeAPI(t, 200, 0, nil)
	var lookups, lists atomic.Int32
	pods := func(context.Context, Fn) ([]string, error) { lists.Add(1); return nil, ErrNotFound }
	addr, d, act := domainServer(t, fnPublicLookup(1, 0, 0, &lookups), pods, NewWaker(api.URL, "tok"))
	for name, change := range map[string]func(*function.DomainEntry){
		"another function":   func(e *function.DomainEntry) { e.FunctionID = fnB },
		"another project":    func(e *function.DomainEntry) { e.ProjectID = "p2" },
		"without the mark":   func(e *function.DomainEntry) { e.FunctionID, e.Label = fnB, fnHostB },
		"a label nobody has": func(e *function.DomainEntry) { e.Label = "nope-0d0d0d" },
	} {
		e := fnDomainEntry(t, fnCustom)
		change(&e)
		publish(t, d, e)
		if code, _, _ := callHost(t, sniClient(addr, fnCustom, false), fnCustom, "/", nil); code != 404 {
			t.Errorf("%s: %d, want 404", name, code)
		}
	}
	if wakes.Load() != 0 || lists.Load() != 0 || len(takeIDs(act)) != 0 {
		t.Fatalf("cost %d wakes, %d pod lists", wakes.Load(), lists.Load())
	}
}

// An open stream, WebSocket or held request of a custom domain ends within 5 s of the domain's end, also while the
// cluster does not answer; a renewal of the same binding ends nothing, and the function's own host goes on.
func TestFnDomainEndsWhatIsOpen(t *testing.T) {
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			c, rw, _ := w.(http.Hijacker).Hijack()
			defer c.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = rw.Flush()
			_, _ = io.Copy(io.Discard, rw)
			return
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	const live = 2*fnMarkEvery + fnMarkEvery/2
	for name, tc := range map[string]struct {
		end  func(t *testing.T, d *FnDomains, e function.DomainEntry)
		ends bool
	}{
		"removed": {func(t *testing.T, d *FnDomains, _ function.DomainEntry) { publish(t, d) }, true},
		"bound again": {func(t *testing.T, d *FnDomains, e function.DomainEntry) {
			e.BindingID = "b2"
			publish(t, d, e)
		}, true},
		"the proof ends": {func(t *testing.T, d *FnDomains, e function.DomainEntry) {
			e.ProofUntil = time.Now().Add(time.Second)
			publish(t, d, e)
		}, true},
		"the certificate ends": {func(t *testing.T, d *FnDomains, e function.DomainEntry) {
			e.Chain, e.Key = fnCert(t, e.Hostname, time.Now().Add(time.Second))
			publish(t, d, e)
		}, true},
		"the snapshot ends": {func(t *testing.T, d *FnDomains, e function.DomainEntry) {
			if err := d.load(snapshot(time.Now().Add(time.Second), e)); err != nil {
				t.Error(err)
			}
		}, true},
		"renewed": {func(t *testing.T, d *FnDomains, e function.DomainEntry) {
			e.Chain, e.Key = fnCert(t, e.Hostname, time.Now().Add(2*time.Hour))
			publish(t, d, e)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, _, _ := wakeAPI(t, 200, 0, nil)
			var n atomic.Int32
			var away atomic.Bool
			over := make(chan struct{})
			lookup := func(ctx context.Context, host string) (Fn, error) {
				if away.Load() { // the cluster's list hangs
					<-over
					return Fn{}, errors.New("no answer")
				}
				f, err := fnPublicLookup(port, 1000, 1000, &n)(ctx, host)
				if host == fnHostB { // never ready
					f.Public, f.Auth = true, fnAuthNone
				}
				return f, err
			}
			pods := func(_ context.Context, f Fn) ([]string, error) {
				if f.ID == fnB {
					return nil, ErrNotReady
				}
				return fnAddr(f), nil
			}
			addr, d, _ := domainServer(t, lookup, pods, NewWaker(api.URL, "tok"))
			t.Cleanup(func() { close(over) })
			e := fnDomainEntry(t, fnCustom)
			held := fnDomainEntry(t, "held.shop.test")
			held.FunctionID, held.Label = fnB, fnHostB
			publish(t, d, e, held)

			ended := map[string]chan struct{}{}
			open := func(kind, host, extra, want string) {
				c, err := tls.Dial("tcp", addr, &tls.Config{ServerName: host, InsecureSkipVerify: true})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Close() })
				fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: %s\r\n%s\r\n", host, extra)
				br := bufio.NewReader(c)
				if want != "" {
					if line, _ := br.ReadString('\n'); !strings.Contains(line, want) {
						t.Fatalf("%s: %q", kind, line)
					}
				}
				done := make(chan struct{})
				ended[kind] = done
				go func() {
					defer close(done)
					if want == "" { // held: the answer is its end
						if line, _ := br.ReadString('\n'); !strings.Contains(line, "404") && !t.Failed() && tc.ends {
							t.Errorf("a held request: %q, want 404", line)
						}
						return
					}
					_, _ = io.Copy(io.Discard, br)
				}()
			}
			open("stream", fnCustom, "", "200")
			open("websocket", fnCustom, "Connection: Upgrade\r\nUpgrade: websocket\r\n", "101")
			open("held", "held.shop.test", "", "")
			open("native", fnHostA+"."+fnPub, "", "200")
			time.Sleep(200 * time.Millisecond)
			away.Store(tc.ends)
			tc.end(t, d, e)
			if !tc.ends {
				select {
				case <-ended["stream"]:
					t.Fatal("a renewal ended the stream")
				case <-ended["websocket"]:
					t.Fatal("a renewal ended the WebSocket")
				case <-time.After(live):
				}
				return
			}
			limit := time.After(5 * time.Second)
			for _, kind := range []string{"stream", "websocket"} {
				select {
				case <-ended[kind]:
				case <-limit:
					t.Fatalf("the %s was open 5 s after the domain's end", kind)
				}
			}
			if name == "removed" {
				select {
				case <-ended["held"]:
				case <-limit:
					t.Fatal("the held request was held 5 s after the domain's end")
				}
			}
			select {
			case <-ended["native"]:
				t.Fatal("the function's own host lost its stream")
			case <-time.After(fnMarkEvery):
			}
		})
	}
}

// A request that waited for an instance does not reach it when its custom domain ended meanwhile: here right before the
// list names the instance, so the periodic look has not seen it.
func TestFnDomainWaitingRequestIsCheckedAgain(t *testing.T) {
	var reached, lookups, lists atomic.Int32
	_, port := upstream(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	api, _, _ := wakeAPI(t, 200, 0, nil)
	var d *FnDomains
	e := fnDomainEntry(t, fnCustom)
	e.BindingID = "b2" // the name was given up and bound again
	pods := func(_ context.Context, f Fn) ([]string, error) {
		if lists.Add(1) == 1 {
			return nil, ErrNotReady
		}
		publish(t, d, e)
		return fnAddr(f), nil
	}
	addr, d, _ := domainServer(t, fnPublicLookup(port, 0, 0, &lookups), pods, NewWaker(api.URL, "tok"))
	publish(t, d, fnDomainEntry(t, fnCustom))
	if code, _, _ := callHost(t, sniClient(addr, fnCustom, false), fnCustom, "/", nil); code != 404 || reached.Load() != 0 {
		t.Fatalf("%d, %d requests reached the instance; want 404 and none", code, reached.Load())
	}
}

// slowLister is a cluster whose Deployment list, or whose pod list from the second on, hangs until over.
type slowLister struct {
	fnPublicLister
	slowPods bool
	lists    atomic.Int32
	over     chan struct{}
}

func (c *slowLister) ListCRsAllNamespaces(ctx context.Context, group, version, plural, sel string) ([]map[string]any, error) {
	if !c.slowPods {
		c.lists.Add(1)
		<-c.over
	}
	return c.fnPublicLister.ListCRsAllNamespaces(ctx, group, version, plural, sel)
}

func (c *slowLister) ListPods(context.Context, string, string) ([]map[string]any, error) {
	if c.lists.Add(1) == 1 { // the request is held for this one
		return []map[string]any{{"metadata": map[string]any{}, "status": map[string]any{"phase": "Pending"}}}, nil
	}
	<-c.over
	return nil, nil // no instance: a request still there would ask for one
}

// A request that waits for a list of the cluster ends with its custom domain, not with the list, and what the list then
// says starts nothing for it: no activity and no wake.
func TestFnDomainEndsDuringAList(t *testing.T) {
	for name, slowPods := range map[string]bool{"the Deployments": false, "the pods, while held": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, wakes, _ := wakeAPI(t, 200, 0, nil)
			c := &slowLister{slowPods: slowPods, over: make(chan struct{})}
			c.set([]map[string]any{fnPublicDeployment(fnA, fnHostA, 1)}, nil)
			answer := sync.OnceFunc(func() { close(c.over) })
			addr, d, act := domainServer(t, K8sFnPublicLookup(c), K8sFnPublicPods(c), NewWaker(api.URL, "tok"))
			t.Cleanup(answer)
			e := fnDomainEntry(t, fnCustom)
			e.ProofUntil = time.Now().Add(time.Second)
			publish(t, d, e)
			client := sniClient(addr, fnCustom, false)
			client.Timeout = time.Until(e.ProofUntil) + 5*time.Second
			if code, _, _ := callHost(t, client, fnCustom, "/", nil); code != 404 {
				t.Errorf("answered %d, want 404", code)
			}
			if want := map[bool]int32{false: 1, true: 2}[slowPods]; c.lists.Load() < want {
				t.Fatalf("%d lists: the request did not wait for the slow one", c.lists.Load())
			}
			waitIdle(t, act)
			answer()
			time.Sleep(200 * time.Millisecond)
			act.mu.Lock()
			defer act.mu.Unlock()
			if n := act.requests[fnA]; wakes.Load() != 0 || len(act.inflight) != 0 || (!slowPods && n != 0) {
				t.Fatalf("after the list: %d wakes, %d requests counted, in flight %v", wakes.Load(), n, act.inflight)
			}
		})
	}
}

// A request whose client has not sent its whole body, or does not read its answer, ends with its custom domain too: the
// end of the request to the instance alone would leave the proxy waiting for the client, and the function awake.
func TestFnDomainEndsASlowClient(t *testing.T) {
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/endless" {
			for b := make([]byte, 1<<20); ; {
				if _, err := w.Write(b); err != nil {
					return
				}
			}
		}
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	for name, tc := range map[string]struct {
		request string
		pods    FnPods
		status  string // "": the answer is under way
	}{
		"an upload":                   {"POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000\r\n\r\npart", fnLocal, "404"},
		"an upload of unknown length": {"POST / HTTP/1.1\r\nHost: %s\r\nTransfer-Encoding: chunked\r\n\r\n4\r\npart\r\n", fnLocal, "404"},
		"an upload held for a start":  {"POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000\r\n\r\npart", func(context.Context, Fn) ([]string, error) { return nil, ErrNotReady }, "404"},
		"an answer nobody reads":      {"GET /endless HTTP/1.1\r\nHost: %s\r\n\r\n", fnLocal, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, _, _ := wakeAPI(t, 200, 0, nil)
			var n atomic.Int32
			addr, d, act := domainServer(t, fnPublicLookup(port, 1000, 1000, &n), tc.pods, NewWaker(api.URL, "tok"))
			publish(t, d, fnDomainEntry(t, fnCustom))
			c, err := tls.Dial("tcp", addr, &tls.Config{ServerName: fnCustom, InsecureSkipVerify: true})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			fmt.Fprintf(c, tc.request, fnCustom)
			time.Sleep(300 * time.Millisecond)
			if idle(act) {
				t.Fatal("the request is not in flight")
			}
			publish(t, d)
			start := time.Now()
			if tc.status != "" {
				_ = c.SetReadDeadline(start.Add(5 * time.Second))
				if line, err := bufio.NewReader(c).ReadString('\n'); !strings.Contains(line, tc.status) {
					t.Errorf("answered %q %v, want %s", line, err, tc.status)
				}
			}
			for !idle(act) {
				if time.Since(start) > fnStuckAfter+3*fnMarkEvery {
					t.Fatalf("in flight %s after the domain's end", time.Since(start))
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// post sends a POST to host and returns the answer's status and body.
func post(c *http.Client, url, host string) (int, string, error) {
	req, _ := http.NewRequest("POST", url, strings.NewReader("order"))
	req.Host = host
	res, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, string(b), err
}

// After a held request ended with its custom domain or its function's public mark, the same HTTP/1.1 client is served as
// any other: its next requests get the 404 of a function that is gone, or reach the instance, and never an empty 200.
func TestFnPublicClientGoesOnAfterAnEndedRequest(t *testing.T) {
	for name, custom := range map[string]bool{"the domain is bound again": true, "the mark is lost and set again": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				_, _ = w.Write(append([]byte("served "), b...))
			}))
			api, _, _ := wakeAPI(t, 200, 0, nil)
			marked := []map[string]any{fnPublicDeployment(fnA, fnHostA, port)}
			c := &fnPublicLister{deployments: marked}
			var ready atomic.Bool
			pods := func(ctx context.Context, f Fn) ([]string, error) {
				if !ready.Load() {
					return nil, ErrNotReady
				}
				return fnLocal(ctx, f)
			}
			addr, d, _ := domainServer(t, K8sFnPublicLookup(c), pods, NewWaker(api.URL, "tok"))
			e := fnDomainEntry(t, fnCustom)
			publish(t, d, e)
			host := fnHostA + "." + fnPub
			if custom {
				host = fnCustom
			}
			client := sniClient(addr, host, false)
			go func() {
				time.Sleep(300 * time.Millisecond) // the request is held
				if custom {
					e.BindingID = "b2"
					publish(t, d, e)
				} else {
					c.set(nil, nil)
				}
			}()
			if code, _, res := callHost(t, client, host, "/", nil); code != 404 || res.ProtoMajor != 1 {
				t.Fatalf("the held request: %d over %s, want 404 over HTTP/1.1", code, res.Proto)
			}
			ready.Store(true)
			if !custom {
				if code, body, err := post(client, "https://"+host+"/", host); code != 404 {
					t.Fatalf("without the mark: %d %q %v, want 404", code, body, err)
				}
				c.set(marked, nil)
			}
			code, body, err := post(client, "https://"+host+"/", host)
			for start := time.Now(); code == 404 && time.Since(start) < 5*time.Second; { // until the list is read again
				time.Sleep(50 * time.Millisecond)
				code, body, err = post(client, "https://"+host+"/", host)
			}
			if code != 200 || body != "served order" {
				t.Fatalf("served again: %d %q %v, want the instance's answer", code, body, err)
			}
		})
	}
}

// lateWriter holds the answer back until the proxy ends the request, as a slow client does with the end of one.
type lateWriter struct {
	http.ResponseWriter
	cut  chan struct{}
	once *sync.Once
}

func (w lateWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w lateWriter) SetReadDeadline(t time.Time) error {
	err := http.NewResponseController(w.ResponseWriter).SetReadDeadline(t)
	w.once.Do(func() { close(w.cut) })
	return err
}

func (w lateWriter) Write(b []byte) (int, error) {
	<-w.cut
	time.Sleep(100 * time.Millisecond) // the server sees the failed read
	return w.ResponseWriter.Write(b)
}

// An answer that is complete just as its function loses the mark goes out without "Connection: close". The next request
// on its connection is not answered with an empty 200.
func TestFnPublicNoEmptyAnswerAfterALateOne(t *testing.T) {
	t.Parallel()
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	api, _, _ := wakeAPI(t, 200, 0, nil)
	c := &fnPublicLister{deployments: []map[string]any{fnPublicDeployment(fnA, fnHostA, port)}}
	h := PublicFunctionHandler(fnPub, NewFnPublic(), K8sFnPublicLookup(c), fnLocal, NewWaker(api.URL, "tok"), NewActivity(), quiet)
	var first atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if first.CompareAndSwap(false, true) {
			w = lateWriter{w, make(chan struct{}), new(sync.Once)}
		}
		h.ServeHTTP(w, r)
	}))
	defer s.Close()
	go func() {
		time.Sleep(300 * time.Millisecond) // the answer is under way
		c.set(nil, nil)
	}()
	host := fnHostA + "." + fnPub
	if code, body, err := post(s.Client(), s.URL, host); code != 200 || body != "ok" || err != nil {
		t.Fatalf("the late answer: %d %q %v", code, body, err)
	}
	if code, body, err := post(s.Client(), s.URL, host); code == 200 {
		t.Fatalf("the next request: %d %q %v, want no success", code, body, err)
	}
	if code, _, err := post(s.Client(), s.URL, host); code != 404 {
		t.Fatalf("on a new connection: %d %v, want 404", code, err)
	}
}

// A client that closes its sending side while its POST is looked up or held, and goes on reading, looks to the server
// like one that went away. No instance gets the request, so the client must not read a success.
func TestFnHalfClosedClientGetsNoEmptyAnswer(t *testing.T) {
	for _, public := range []bool{true, false} {
		for _, stage := range []string{"function lookup", "pod lookup", "held", "wake"} {
			t.Run(fmt.Sprintf("public=%v/%s", public, stage), func(t *testing.T) {
				t.Parallel()
				var served atomic.Int32
				_, port := upstream(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served.Add(1) }))
				reached := make(chan struct{})
				arrive := sync.OnceFunc(func() { close(reached) })
				api, _, _ := wakeAPI(t, 200, 0, func() { arrive(); time.Sleep(time.Second) })
				lookup := func(ctx context.Context, _ string) (Fn, error) {
					if stage == "function lookup" {
						arrive()
						<-ctx.Done()
					}
					return Fn{ID: fnA, Port: port, Public: public, Auth: "none"}, nil
				}
				pods := func(ctx context.Context, f Fn) ([]string, error) {
					switch stage {
					case "pod lookup":
						arrive()
						time.Sleep(time.Second)
					case "held":
						arrive()
						return nil, ErrNotReady
					case "wake":
						return nil, ErrNotFound
					}
					return fnLocal(ctx, f)
				}
				wk, host := NewWaker(api.URL, "tok"), fnHostA+"."+fnDom
				h := FunctionHandler(fnDom, lookup, pods, wk, NewActivity(), quiet)
				if public {
					host = fnHostA + "." + fnPub
					h = PublicFunctionHandler(fnPub, NewFnPublic(), lookup, pods, wk, NewActivity(), quiet)
				}
				s := httptest.NewTLSServer(h)
				defer s.Close()
				c, err := tls.Dial("tcp", s.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true})
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(20 * time.Second))
				fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: 0\r\n\r\n", host)
				select {
				case <-reached:
				case <-time.After(10 * time.Second):
					t.Fatal("the request did not get to the " + stage)
				}
				if err := c.CloseWrite(); err != nil {
					t.Fatal(err)
				}
				if b, err := io.ReadAll(c); len(b) != 0 || err != nil || served.Load() != 0 {
					t.Fatalf("read %q, %v; the instance got %d requests; want a closed connection and none", b, err, served.Load())
				}
			})
		}
	}
}

// stoppedConn is a client's connection that reads nothing more once stop is closed, and stays open.
type stoppedConn struct {
	net.Conn
	stop, over chan struct{}
}

func (c stoppedConn) Read(b []byte) (int, error) {
	select {
	case <-c.stop:
		<-c.over
		return 0, io.EOF
	default:
		return c.Conn.Read(b)
	}
}

// Over HTTP/2 a client that stops reading its connection blocks the frame under way, and the reset of the stream waits
// behind it: the request ends with its custom domain all the same. Until then the connection is left alone.
func TestFnDomainEndsAStoppedHTTP2Client(t *testing.T) {
	t.Parallel()
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for b := make([]byte, 1<<20); ; {
			if _, err := w.Write(b); err != nil {
				return
			}
		}
	}))
	api, _, _ := wakeAPI(t, 200, 0, nil)
	var n atomic.Int32
	addr, d, act := domainServer(t, fnPublicLookup(port, 1000, 1000, &n), fnLocal, NewWaker(api.URL, "tok"))
	publish(t, d, fnDomainEntry(t, fnCustom))
	stop, over := make(chan struct{}), make(chan struct{})
	defer close(over)
	client := sniClient(addr, fnCustom, true)
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		c, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		_ = c.(*net.TCPConn).SetReadBuffer(4 << 10) // full long before the window of the stream is
		return stoppedConn{c, stop, over}, nil
	}
	res, err := client.Get("https://" + fnCustom + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.ProtoMajor != 2 || res.StatusCode != 200 {
		t.Fatalf("%s %d", res.Proto, res.StatusCode)
	}
	close(stop)
	time.Sleep(fnStuckAfter + 2*fnMarkEvery)
	if idle(act) {
		t.Fatal("the request ended while its domain was served")
	}
	publish(t, d)
	for start := time.Now(); !idle(act); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > fnStuckAfter+3*fnMarkEvery {
			t.Fatalf("in flight %s after the domain's end", time.Since(start))
		}
	}
}

// Over HTTP/2 the requests of several functions share a connection: the upload of the one that lost the mark ends, and
// the other's goes on to its end.
func TestFnPublicEndsOneUploadOfAConnection(t *testing.T) {
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = w.Write(b)
	}))
	api, _, _ := wakeAPI(t, 200, 0, nil)
	kept := fnPublicDeployment(fnB, fnHostB, port)
	c := &fnPublicLister{deployments: []map[string]any{fnPublicDeployment(fnA, fnHostA, port), kept}}
	addr, _, act := domainServer(t, K8sFnPublicLookup(c), fnLocal, NewWaker(api.URL, "tok"))
	// One transport connection for both: the name is the address the client dials, the Host each function's.
	client := sniClient(addr, fnHostA+"."+fnPub, true)
	type answer struct {
		code int
		body string
		err  error
	}
	upload := func(host string) (*io.PipeWriter, chan answer) {
		pr, pw := io.Pipe()
		req, _ := http.NewRequest("POST", "https://"+addr+"/", pr)
		req.Host = host + "." + fnPub
		done := make(chan answer, 1)
		go func() {
			res, err := client.Do(req)
			if err != nil {
				done <- answer{err: err}
				return
			}
			defer res.Body.Close()
			b, err := io.ReadAll(res.Body)
			if res.ProtoMajor != 2 {
				err = fmt.Errorf("over %s", res.Proto)
			}
			done <- answer{res.StatusCode, string(b), err}
		}()
		_, _ = io.WriteString(pw, "first ")
		return pw, done
	}
	lost, lostDone := upload(fnHostA)
	defer lost.Close()
	other, otherDone := upload(fnHostB)
	time.Sleep(300 * time.Millisecond)
	c.set([]map[string]any{kept}, nil)
	select {
	case a := <-lostDone:
		if a.code != 404 {
			t.Errorf("the upload of the function without the mark: %+v, want 404", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the upload was open 5 s after its function lost the mark")
	}
	time.Sleep(2 * fnMarkEvery) // past the time the ended one had for its answer
	_, _ = io.WriteString(other, "last")
	_ = other.Close()
	if a := <-otherDone; a.code != 200 || a.body != "first last" || a.err != nil {
		t.Errorf("the other function's upload: %+v", a)
	}
	waitIdle(t, act)
}

// secretCluster answers the reads of the domain Secret.
type secretCluster struct {
	FnLister
	mu   sync.Mutex
	data map[string][]byte
	err  error
}

func (c *secretCluster) GetSecretData(context.Context, string, string) (map[string][]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data, c.err
}

// A read that fails, finds nothing or finds something malformed leaves the domains as they are, to the end they had; an
// empty snapshot takes them away at once. Neither the error nor the log has a word of what was read.
func TestFnDomainsPoll(t *testing.T) {
	d := NewFnDomains(fnPub, "sandbox-system")
	until := time.Now().Add(2 * time.Second)
	good := snapshot(until, fnDomainEntry(t, fnCustom))
	twoKeys := fnDomainEntry(t, "b.shop.test")
	twoKeys.Key = fnDomainEntry(t, "b.shop.test").Key
	c := &secretCluster{data: map[string][]byte{function.DomainSnapshotKey: good}}
	if err := d.poll(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(10 * time.Minute)
	bad := map[string]*secretCluster{
		"the API refuses":   {err: &kamajik8s.APIError{Status: 403, Message: "PRIVATE"}},
		"the API is away":   {err: errors.New("PRIVATE")},
		"no Secret":         {},
		"no snapshot in it": {data: map[string][]byte{"other": []byte("PRIVATE")}},
		"not JSON":          {data: map[string][]byte{function.DomainSnapshotKey: []byte("PRIVATE")}},
		"a key that is not the certificate's": {data: map[string][]byte{
			function.DomainSnapshotKey: snapshot(later, fnDomainEntry(t, fnCustom), twoKeys)}},
	}
	for name, c := range bad {
		err := d.poll(t.Context(), c)
		if err == nil || strings.Contains(err.Error(), "PRIVATE") || strings.Contains(err.Error(), "shop.test") {
			t.Errorf("%s: %v", name, err)
		}
		if b, ok := d.find(fnCustom); !ok || !b.until.Equal(until) {
			t.Errorf("%s: served %v until %s, want the end it had, %s", name, ok, b.until, until)
		}
	}
	var logged bytes.Buffer
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	d.Run(ctx, bad["the API refuses"], slog.New(slog.NewTextHandler(&logged, nil)))
	if s := logged.String(); !strings.Contains(s, "status 403") || strings.Contains(s, "PRIVATE") {
		t.Errorf("logged %q", s)
	}
	time.Sleep(time.Until(until))
	if _, ok := d.find(fnCustom); ok {
		t.Error("served after the end of the last good snapshot")
	}
	publish(t, d, fnDomainEntry(t, fnCustom))
	if err := d.poll(t.Context(), &secretCluster{data: map[string][]byte{function.DomainSnapshotKey: snapshot(later)}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.find(fnCustom); ok {
		t.Error("served after a snapshot without it")
	}
}
