//go:build integration && guest

package integration

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// lbHTTPMembers starts three members in the guest. Each answers its name, then the head of the request it got, and
// counts the request in /run/lb-http-hits. GET /ready is the health check's: it is not counted, and answers 503 while
// /run/lb-http-down-<name> exists, with the port still accepting connections.
const lbHTTPMembers = `cat > /usr/local/bin/lb-http <<'EOF'
#!/bin/sh
body="$1
"
first=
while IFS= read -r line; do
  line=$(printf %s "$line" | tr -d '\r')
  [ -n "$line" ] || break
  first=${first:-$line}
  body="$body$line
"
done
status="200 OK"
case "$first" in
  "GET /ready "*) [ ! -e "/run/lb-http-down-$1" ] || status="503 Service Unavailable" ;;
  *) echo "$1" >> /run/lb-http-hits ;;
esac
printf 'HTTP/1.1 %s\r\nContent-Type: text/plain\r\nContent-Length: %s\r\nConnection: close\r\n\r\n%s' "$status" "${#body}" "$body"
EOF
chmod 0755 /usr/local/bin/lb-http
: > /run/lb-http-hits
for m in api-1:18081 api-2:18082 web:18083; do
  systemd-run -q --unit=lb-http-${m%:*} socat TCP-LISTEN:${m#*:},bind=127.0.0.1,fork,reuseaddr "EXEC:/usr/local/bin/lb-http ${m%:*}"
done`

// lbHTTPTime is how long lbHTTPBehaves may take: four minutes, and never the last two of ctx, which are the caller's.
func lbHTTPTime(ctx context.Context) (context.Context, context.CancelFunc) {
	end := time.Now().Add(4 * time.Minute)
	if last, bound := ctx.Deadline(); bound && last.Add(-2*time.Minute).Before(end) {
		end = last.Add(-2 * time.Minute)
	}
	return context.WithDeadline(ctx, end)
}

// ended waits, 45 seconds at most, until every command the product started in the guest has ended. A push whose time is
// over leaves its script running there, and the next push would meet it.
func (g *guestAgent) ended() {
	for end := time.Now().Add(45 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		g.mu.Lock()
		busy := false
		for _, run := range g.runs {
			busy = busy || !run.done
		}
		g.mu.Unlock()
		if !busy {
			return
		}
	}
}

// lbHTTPBehaves pushes HTTP rules and cookie sessions to the appliance of TestLBApplianceTLS, with the product's own
// renderer and push, and asks the image's HAProxy for the answers from outside the guest. https is the mapped port
// 443, plain the mapped port 8443, which serves HTTP here. files and leaves are the two certificates in use, of
// a.example.org and b.example.org; they stay in place for the caller, which removes them.
//
// Shown, over HTTP/1.1 and HTTP/2: the first rule that matches wins, whatever its action, and the other order gives
// the other answer; exact paths and whole-segment prefixes on the raw path; the Host header without its case and
// port, apart from the name TLS asked for; fixed answers and the redirect, which reach no member; the scheme a member
// reads; cookies that keep a client on its member over a reload, and let it go while that member's check fails; 503
// where no member is left; and a refused config that changes no answer. Over HTTP/1.1 alone: a repeated Host header.
//
// It needs what its caller does: Docker with privileged containers, and the guest images or their package mirrors
// (lbImage). A failure names the request and never prints a cookie's value, a key or what the guest wrote.
func lbHTTPBehaves(ctx context.Context, t *testing.T, g *guestAgent, ps *pve.Service, https, plain string, files []pve.LBCertFile, leaves []*x509.Certificate) {
	// A failure here, a command in the guest and the time included, is this subtest's: the caller goes on, with time
	// left and no push under way.
	defer g.ended()
	ctx, cancel := lbHTTPTime(ctx)
	defer cancel()
	g = &guestAgent{t: t, c: g.c}
	g.run(ctx, lbHTTPMembers)
	member := func(id string, port int) pve.LBMember {
		return pve.LBMember{ServerID: id, Port: port, Weight: 1, Address: "127.0.0.1", Stamp: "stamp-" + id}
	}
	pool := func(name string, cookie bool, members ...pve.LBMember) pve.LBPool {
		p := pve.LBPool{Name: name, Protocol: "http", Algorithm: "roundrobin", Members: members,
			HealthCheck: &pve.LBHealthCheck{Type: "http", Path: "/ready", Interval: 1, Timeout: 1, Rise: 1, Fall: 1}}
		if cookie {
			p.SessionPersistence = &pve.LBPersistence{Type: "cookie", Timeout: 600}
		}
		return p
	}
	one, two, web := member("201", 18081), member("202", 18082), member("203", 18083)
	const a, b = "a.example.org", "b.example.org"
	// api and open have the same two members and are reached by a rule alone, one over HTTPS and one over HTTP.
	spec := pve.LBSpec{
		Listeners: []pve.LBListener{
			{Port: 443, Protocol: "https", Pool: "web", Certificates: []string{"a", "b"}, CertFiles: []string{files[0].Name, files[1].Name}, Rules: []pve.LBHTTPRule{
				{Host: a, PathPrefix: "/api", Action: "forward", Pool: "api"},
				{Host: a, Path: "/api/x", Action: "fixed", Status: 503},
				{Host: a, Path: "/exact", Action: "fixed", Status: 200},
				{Host: b, PathPrefix: "/private", Action: "fixed", Status: 403},
				{Host: b, PathPrefix: "/", Action: "fixed", Status: 404},
			}},
			{Port: 8443, Protocol: "http", Pool: "plain", Rules: []pve.LBHTTPRule{
				{Host: a, PathPrefix: "/api", Action: "forward", Pool: "open"},
				{Host: a, Action: "redirect_https"},
			}},
		},
		Pools: []pve.LBPool{pool("web", true, web), pool("api", true, one, two), pool("open", true, one, two), pool("plain", false, web)},
	}
	push := func(s pve.LBSpec) string {
		t.Helper()
		asked := l4Copy(s) // Validate clears what the platform fills in
		if why := asked.Validate(); why != "" {
			t.Fatal(why)
		}
		config := pve.RenderHAProxy(s)
		if !pve.LBHTTPFits(config) {
			t.Fatal("the HTTP rules render to no config that can be pushed")
		}
		if _, err := ps.PushHAProxy(ctx, "n1", 100, config, files...); err != nil {
			t.Fatal("HAProxy did not take the HTTP rules")
		}
		return config
	}
	serving := func(config string) {
		t.Helper()
		if ok, _, err := ps.HAProxyServing(ctx, "n1", 100, lbSum(config), files...); err != nil || !ok {
			t.Fatal("HAProxy does not serve the HTTP rules that were pushed")
		}
	}
	// until waits for the members' checks: down names the servers that fail theirs, in every pool.
	until := func(down ...string) {
		t.Helper()
		wait, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		for ; ; time.Sleep(300 * time.Millisecond) {
			health, notLoaded, err := ps.LBHealth(ctx, "n1", 100, spec)
			if err == nil && len(notLoaded) == 0 && len(health) == 6 && !slices.ContainsFunc(health, func(h pve.LBMemberHealth) bool {
				return h.Status != map[bool]string{true: "DOWN", false: "UP"}[slices.Contains(down, h.ServerID)]
			}) {
				return
			}
			if wait.Err() != nil {
				t.Fatalf("the members' checks do not show %q down and the others up: %+v, not loaded %q", down, health, notLoaded)
			}
		}
	}
	hits := func() int {
		t.Helper()
		var n int
		if _, err := fmt.Sscan(g.run(ctx, "wc -l < /run/lb-http-hits"), &n); err != nil {
			t.Fatal("the members' count of requests cannot be read")
		}
		return n
	}

	config := push(spec)
	serving(config)
	// The pair's rendering of the same rules goes through the parser too; the single appliance's is the file in use.
	if err := g.c.CopyToContainer(ctx, []byte(pve.RenderHAProxyOn(spec, []string{"203.0.113.10"})), "/root/http-pair.cfg", 0o600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"/etc/haproxy/haproxy.cfg", "/root/http-pair.cfg"} {
		if code, out, stderr := g.sh(ctx, "http-check", "haproxy", "-c", "-f", file); code != 0 || strings.Contains(out+stderr, "WARNING") || strings.Contains(out+stderr, "ALERT") {
			t.Errorf("haproxy -c has a word to say on the HTTP rules in %s (exit %d)", file, code)
		}
	}
	until()

	type answer struct {
		status         int
		body, location string // body is its first line: a member's name, or the text of a fixed answer
		cookie         *http.Cookie
		leaf           *x509.Certificate
	}
	// get makes one request on a connection of its own. sni "" is plain HTTP. What a member was sent is checked here,
	// for every request that reaches one: the path as the client wrote it, one scheme, and not the session cookie.
	get := func(sni string, h2 bool, host, path string, cookies ...*http.Cookie) answer {
		t.Helper()
		to, scheme, lie := "http://"+plain, "http", "https"
		if sni != "" {
			to, scheme, lie = "https://"+https, "https", "http"
		}
		what := fmt.Sprintf("%s %s%s (TLS name %q, HTTP/2 %v)", scheme, host, path, sni, h2)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, to+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("X-Forwarded-Proto", lie)
		for _, c := range cookies {
			req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}
		client := &http.Client{
			// The certificate is compared by the caller; step 2 of the test verifies the chains.
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{ServerName: sni, InsecureSkipVerify: true}, ForceAttemptHTTP2: h2, DisableKeepAlives: true},
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if (res.ProtoMajor == 2) != h2 {
			t.Errorf("%s was answered in %s", what, res.Proto)
		}
		name, head, _ := strings.Cut(string(raw), "\n")
		got := answer{status: res.StatusCode, body: name, location: res.Header.Get("Location")}
		if res.TLS != nil {
			got.leaf = res.TLS.PeerCertificates[0]
		}
		if name == "web" || strings.HasPrefix(name, "api-") {
			low := strings.ToLower(head)
			if !strings.HasPrefix(head, "GET "+path+" HTTP/1.1\n") || strings.Count(low, "x-forwarded-proto:") != 1 || !strings.Contains(low, "x-forwarded-proto: "+scheme+"\n") {
				t.Errorf("%s: the member did not get the path as sent and X-Forwarded-Proto %s once", what, scheme)
			}
			// The session cookie of the pool that answers is HAProxy's own and ends there.
			if c := map[string]string{"https/web": "PCLB_web", "https/api": "PCLB_api", "http/api": "PCLB_open"}[scheme+"/"+name[:3]]; c != "" && strings.Contains(head, c+"=") {
				t.Errorf("%s: the member got its pool's session cookie", what)
			}
		}
		for _, c := range res.Cookies() {
			if got.cookie != nil || !c.HttpOnly || c.Secure != (scheme == "https") {
				t.Errorf("%s: cookie %s (HttpOnly %v, Secure %v), want one cookie, HttpOnly, and Secure on HTTPS alone", what, c.Name, c.HttpOnly, c.Secure)
			}
			got.cookie = c
		}
		return got
	}

	// 1. Which rule answers. want is a fixed answer's text or the member; api- is either of its two.
	before, forwarded := hits(), 0
	for _, c := range []struct {
		sni, host, path string
		status          int
		want            string
		leaf            int
	}{
		{a, a, "/api", 200, "api-", 0},
		{a, a, "/api/x?q=1", 200, "api-", 0}, // the fixed answer below it matches as well
		{a, a, "/apix", 200, "web", 0},
		{a, a, "/api%2Fx", 200, "web", 0},
		{a, a, "/API", 200, "web", 0},
		{a, a, "/exact", 200, "OK", 0},
		{a, a, "/exact?q=1", 200, "OK", 0},
		{a, a, "/exact/", 200, "web", 0},
		{a, "A.Example.ORG:8443", "/api", 200, "api-", 0},
		{a, b, "/private/x", 403, "Forbidden", 0}, // the Host header decides, not the name TLS asked for
		{b, b, "/privatex", 404, "NotFound", 1},
		{b, a, "/api", 200, "api-", 1},
		{"other.example.org", a, "/api", 200, "api-", 0}, // an unknown name gets the first certificate
		{"other.example.org", "other.example.org", "/api", 200, "web", 0},
	} {
		for _, h2 := range []bool{false, true} {
			got := get(c.sni, h2, c.host, c.path)
			if got.status != c.status || got.body != c.want && (c.want != "api-" || !strings.HasPrefix(got.body, c.want)) {
				t.Errorf("https %s%s (HTTP/2 %v): %d from %q, want %d from %q", c.host, c.path, h2, got.status, got.body, c.status, c.want)
			}
			if !got.leaf.Equal(leaves[c.leaf]) {
				t.Errorf("TLS name %s: not certificate %d", c.sni, c.leaf+1)
			}
			if c.want == "web" || c.want == "api-" {
				forwarded++
			}
		}
	}
	if got := get("", false, "other.example.org", "/api"); got.status != 200 || got.body != "web" || got.cookie != nil {
		t.Errorf("http, no rule matches: status %d, want the default pool's member and no cookie", got.status)
	}
	forwarded++
	// The redirect names the rule's host, not the client's port or spelling, and keeps path and query.
	for _, host := range []string{a, "A.Example.ORG:8443"} {
		if got := get("", false, host, "/apix/y?q=1&r=%2F"); got.status != 308 || got.location != "https://"+a+"/apix/y?q=1&r=%2F" {
			t.Errorf("redirect for %s: %d to %q", host, got.status, got.location)
		}
	}
	// A request that names two hosts is refused, whichever comes first. HAProxy's parser makes one header of the same
	// name sent twice, before any rule can count them: that request names one host, so its rule answers, and the
	// member reads that one name.
	for _, c := range []struct {
		first, second string
		status        int
	}{
		{a, "other.example.org", 400},
		{"other.example.org", a, 400},
		{a, a + ":8443", 400},
		{a, a, 200},
		{a, "A.Example.ORG", 200},
	} {
		probe, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		conn, err := new(net.Dialer).DialContext(probe, "tcp", plain)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		end, _ := probe.Deadline()
		_ = conn.SetDeadline(end)
		fmt.Fprintf(conn, "GET /api HTTP/1.1\r\nHost: %s\r\nHost: %s\r\nConnection: close\r\n\r\n", c.first, c.second)
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("Host %q and %q: %v", c.first, c.second, err)
		}
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != c.status {
			t.Errorf("Host %q and %q: status %d, want %d", c.first, c.second, res.StatusCode, c.status)
		}
		if c.status != 200 {
			continue
		}
		forwarded++
		low := strings.ToLower(string(body))
		if !strings.HasPrefix(low, "api-") || strings.Count(low, "\nhost:") != 1 || !strings.Contains(low, "\nhost: "+a+"\n") {
			t.Errorf("Host %q and %q: the rule's member did not answer, or did not read one Host header", c.first, c.second)
		}
	}
	if got := hits() - before; got != forwarded {
		t.Errorf("the members got %d requests, want the %d that no fixed answer, redirect or refusal took", got, forwarded)
	}

	// 2. Cookie sessions. A client without the cookie reaches both members; one that brings it stays.
	session := func(sni, name string) map[string]*http.Cookie {
		t.Helper()
		of := map[string]*http.Cookie{}
		for range 8 {
			got := get(sni, false, a, "/api")
			if got.cookie == nil || got.cookie.Name != name {
				t.Fatalf("a first request (status %d) sets no cookie %s", got.status, name)
			}
			of[got.body] = got.cookie
		}
		if len(of) != 2 || of["api-1"] == nil || of["api-2"] == nil {
			t.Fatalf("eight clients without a cookie reached %d members, want both", len(of))
		}
		return of
	}
	secure, open := session(a, "PCLB_api"), session("", "PCLB_open")
	webCookie := get(a, false, a, "/").cookie
	if webCookie == nil || webCookie.Name != "PCLB_web" {
		t.Fatal("the default pool sets no cookie PCLB_web")
	}
	stays := func(when string) {
		t.Helper()
		for _, name := range []string{"api-1", "api-2"} {
			for i := range 4 {
				// Both pools' cookies travel together, and neither pool touches the other's.
				got := get(a, i%2 == 1, a, "/api", webCookie, secure[name])
				if got.body != name || got.cookie != nil && got.cookie.Name != "PCLB_api" {
					t.Errorf("%s: an https client of %s did not stay there with its own cookie (status %d)", when, name, got.status)
				}
				if got := get("", false, a, "/api", open[name]); got.body != name {
					t.Errorf("%s: an http client of %s did not stay there (status %d)", when, name, got.status)
				}
			}
		}
		if got := get(a, false, a, "/", webCookie, secure["api-1"]); got.body != "web" || got.cookie != nil && got.cookie.Name != "PCLB_web" {
			t.Errorf("%s: the default pool does not keep to its own cookie (status %d)", when, got.status)
		}
	}
	stays("before a reload")

	// 3. The other order of the two rules that overlap, and of pools and members: the fixed answer now comes first,
	// and every client is still on its member.
	swapped := func(s pve.LBSpec) pve.LBSpec {
		s = l4Copy(s)
		rules := slices.Clone(s.Listeners[0].Rules)
		rules[0], rules[1] = rules[1], rules[0]
		s.Listeners[0].Rules = rules
		return s
	}
	spec = swapped(spec)
	slices.Reverse(spec.Pools)
	for _, p := range spec.Pools {
		slices.Reverse(p.Members)
	}
	config = push(spec)
	serving(config)
	until()
	fixedFirst := func(when string) {
		t.Helper()
		for _, h2 := range []bool{false, true} {
			if got := get(a, h2, a, "/api/x?q=1"); got.status != 503 || got.body != "Maintenance" {
				t.Errorf("%s (HTTP/2 %v): status %d, want the fixed answer that is now first", when, h2, got.status)
			}
		}
	}
	fixedFirst("after the rules changed places")
	stays("after a reload with everything in another order")

	// 4. A config HAProxy refuses (its certificate file is not there) with the rules in the first order again: no
	// answer changes.
	refused := swapped(spec)
	refused.Listeners[0].CertFiles = []string{strings.Repeat("f", 64)}
	if _, err := ps.PushHAProxy(ctx, "n1", 100, pve.RenderHAProxy(refused), files...); err == nil || !strings.Contains(err.Error(), "the last config stays in use") {
		t.Fatal("HTTP rules with a missing certificate file were not refused by HAProxy's own check")
	}
	serving(config)
	fixedFirst("after a refused config")
	stays("after a refused config")

	// 5. A member whose check answers 503 while its port accepts connections: its clients move to the other member,
	// in both pools that only a rule reaches. With both down the rule answers 503 and the default pool gets nothing.
	g.run(ctx, "touch /run/lb-http-down-api-1")
	until("201")
	g.run(ctx, "socat -u /dev/null TCP:127.0.0.1:18081")
	for _, c := range []struct {
		sni string
		of  map[string]*http.Cookie
	}{{a, secure}, {"", open}} {
		if got := get(c.sni, false, a, "/api", c.of["api-1"]); got.body != "api-2" || got.cookie == nil || got.cookie.Name != c.of["api-2"].Name {
			t.Errorf("TLS name %q: a client of the member that is down was not moved to the other one with a new cookie (status %d)", c.sni, got.status)
		}
	}
	g.run(ctx, "touch /run/lb-http-down-api-2")
	until("201", "202")
	before = hits()
	for _, sni := range []string{a, ""} {
		if got := get(sni, false, a, "/api"); got.status != 503 || got.body == "Maintenance" {
			t.Errorf("TLS name %q, no member left: status %d, want HAProxy's own 503", sni, got.status)
		}
	}
	if hits() != before {
		t.Error("a request for a pool with no member left reached a member")
	}
	g.run(ctx, "rm /run/lb-http-down-api-1 /run/lb-http-down-api-2")
	until()
	stays("after the members came back")
}
