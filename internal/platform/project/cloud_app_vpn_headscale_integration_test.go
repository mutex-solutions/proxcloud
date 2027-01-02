//go:build integration

package project

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// vpnTestDNS answers for every name what records holds at the time, such as "A 203.0.113.5". nil is a server failure.
func vpnTestDNS(t *testing.T) (string, *atomic.Pointer[[]string]) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	records := &atomic.Pointer[[]string]{}
	srv := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		m := new(dns.Msg).SetReply(q)
		if have := records.Load(); have == nil {
			m.Rcode = dns.RcodeServerFailure
		} else {
			for _, r := range *have {
				if kind, _, _ := strings.Cut(r, " "); dns.StringToType[kind] == q.Question[0].Qtype {
					if rr, err := dns.NewRR(q.Question[0].Name + " 60 IN " + r); err == nil {
						m.Answer = append(m.Answer, rr)
					}
				}
			}
		}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = srv.ActivateAndServe() }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	return listener.Addr().String(), records
}

func TestVPNHeadscaleView(t *testing.T) {
	x, _ := newHookFixture(t, "vpn-networks/vpn-headscale", runManifest(t, "vpn-headscale", false, "server"))
	app := x.order(pgdoc.M{"setup": runSetupMarker, "networks": []string{x.netRow()}}, false)
	x.running(app)
	row, a, in, err := x.h.appRead(x.ctx, "p1", app.row.ID)
	x.must(err)
	const ip = "203.0.113.5"
	a.Values["hostname"], a.Roles[0].PublicIP = "vpn.example.org", ip
	a.VPN.AppliedCIDRs = []string{"10.1.1.0/24", "10.1.2.0/24", "10.1.3.0/24"}
	resolver, records := vpnTestDNS(t)
	x.h.dnsNames.Resolvers = func(context.Context, string) ([]string, error) { return []string{resolver}, nil }
	records.Store(&[]string{"A " + ip})

	guest := func() *runGuest {
		x.px.mu.Lock()
		defer x.px.mu.Unlock()
		for _, v := range x.px.vms {
			if v.guest != nil {
				return v.guest
			}
		}
		t.Fatal("no guest")
		return nil
	}()
	const script = "/opt/proxcloud-app/current/server/vpn-policy"
	guest.Guest.Write(script, `#!/bin/sh
echo '[{"cidr":"10.1.1.0/24","state":"ready"},{"cidr":"10.1.2.0/24","state":"no_rule"},{"cidr":"10.9.0.0/24","state":"ready"}]'`)
	x.must(os.Chmod(guest.Guest.Path(script), 0o700))
	view := func(name string, hidden bool, states ...string) {
		t.Helper()
		policy, hide := x.h.vpnHeadscaleView(x.ctx, row, a, in)
		var got []string
		for i, r := range policy {
			if r.CIDR != a.VPN.AppliedCIDRs[i] {
				t.Errorf("%s: %+v", name, policy)
			}
			got = append(got, r.State)
		}
		if hide != hidden || !slices.Equal(got, states) {
			t.Errorf("%s: hidden %t, %v; want %t, %v", name, hide, got, hidden, states)
		}
	}
	// A network without a rule leaves the links: the rule is made in the dashboard. Others of the guest are not shown.
	view("the name leads here", false, "ready", "no_rule", "unknown")
	for name, have := range map[string]*[]string{
		"another address":       {"A 203.0.113.6"},
		"one address too many":  {"A " + ip, "A 203.0.113.6"},
		"an IPv6 address":       {"A " + ip, "AAAA 2001:db8::1"},
		"no record":             {},
		"the DNS does not work": nil,
	} {
		records.Store(have)
		view(name, true, "ready", "no_rule", "unknown")
	}
	records.Store(&[]string{"A " + ip})

	// Nothing is asked of a server that is being changed, or whose project is suspended.
	quiet := func(name string, hidden bool, states ...string) {
		t.Helper()
		before := x.px.count()
		view(name, hidden, states...)
		if x.px.count() != before {
			t.Errorf("%s: the server was asked", name)
		}
	}
	in.Run.JobID = "job"
	quiet("at work", false, "unknown", "unknown", "unknown")
	in.Run.JobID, a.Status = "", "FAILED"
	quiet("failed", false, "unknown", "unknown", "unknown")
	a.Status = "RUNNING"
	x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
	quiet("suspended", false, "unknown", "unknown", "unknown")
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	a.Installed = false
	quiet("not installed", true)
	a.Installed = true

	// The detail was read before another replica took the app, queued a change or lost the installation.
	_, release, held, err := x.h2.appLock(x.ctx, a.ID, 0)
	if x.must(err); !held {
		t.Fatal("the app is locked")
	}
	quiet("another replica at work", false, "unknown", "unknown", "unknown")
	release()
	x.set("app_instance", a.ID, pgdoc.M{"run.jobId": "job"})
	quiet("a change since", false, "unknown", "unknown", "unknown")
	x.set("app_instance", a.ID, pgdoc.M{"run.jobId": ""})
	stored := func(edit func(*appRow)) {
		t.Helper()
		now, live, _, err := x.h.appRead(x.ctx, "p1", row.ID)
		x.must(err)
		edit(live)
		x.must(setAppRow(now, live))
		_, err = x.h.cloud.Insert(x.ctx, now)
		x.must(err)
	}
	for _, status := range []string{"UPDATING", "FAILED", "DELETING"} {
		stored(func(a *appRow) { a.Status = status })
		quiet("since "+status, false, "unknown", "unknown", "unknown")
	}
	stored(func(a *appRow) { a.Status = "RUNNING" })
	view("at rest again", false, "ready", "no_rule", "unknown")

	// The lock is held until the server has answered, so a suspension waits for that.
	asked, answer := guest.Guest.Path("/asked"), guest.Guest.Path("/answer")
	guest.Guest.Write(script, "#!/bin/sh\n: > '"+asked+"'\ni=0\nuntil [ -e '"+answer+"' ] || [ $i = 100 ]; do i=$((i+1)); sleep 0.1; done\necho '[]'")
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.h.vpnHeadscaleView(x.ctx, row, a, in)
	}()
	for range 100 {
		if _, err := os.Stat(asked); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(asked); err != nil {
		t.Error("the server was not asked")
	}
	if _, release, held, err := x.h2.appLock(x.ctx, a.ID, 0); err != nil || held {
		t.Errorf("the lock is free while the server is asked: %v", err)
		if held {
			release()
		}
	}
	// A change of the customer waits for the answer too. The page that offers it asks every few seconds.
	changed := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		changed <- x.action(x.h2, "p1", app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"networks": []string{x.netRow()}}}, nil)
	}()
	select {
	case w := <-changed:
		t.Errorf("the change did not wait for the read: %d %s", w.Code, w.Body)
		changed <- w
	case <-time.After(500 * time.Millisecond):
	}
	guest.Guest.Write("/answer", "")
	<-done
	if w := <-changed; w.Code != 202 {
		t.Errorf("a change during the read: %d %s", w.Code, w.Body)
	}
	x.running(app)

	stored(func(a *appRow) { a.Roles[0].UUID = "11111111-2222-4333-8444-555555555555" })
	view("another server", false, "unknown", "unknown", "unknown")
}

// An issuer that only leads to private addresses is refused before a server is ordered: the sign-in service could not
// reach it. The firewall in the server decides about what the DNS does not answer, and about later changes.
func TestVPNHeadscaleIssuer(t *testing.T) {
	files := runFiles("vpn-headscale", false, "server")
	manifest := files["vpn-headscale/app.yaml"]
	const after = "  - {key: prepared,"
	manifest.Data = []byte(strings.Replace(string(manifest.Data), after, `  - {key: signIn, type: choice, label: Provider, options: [none, oidc], default: none, required: true}
  - {key: issuer, type: url, label: Issuer, required: true, showIf: {key: signIn, equals: oidc}}
`+after, 1))
	catalog, err := apps.Load(files)
	if err != nil {
		t.Fatal(err)
	}
	x, _ := newHookFixture(t, "vpn-networks/vpn-headscale", catalog)
	resolver, records := vpnTestDNS(t)
	for _, h := range []*Handler{x.h, x.h2} {
		h.dnsNames.Resolvers = func(context.Context, string) ([]string, error) { return []string{resolver}, nil }
	}
	values := func(issuer string) pgdoc.M {
		return pgdoc.M{"networks": []string{x.netRow()}, "signIn": "oidc", "issuer": issuer}
	}
	const first, second = "https://id.example.com/", "https://login.example.com/"
	create, check, data := vpnOrder(x)
	data["values"] = values(first)
	data["values"].(pgdoc.M)["setup"] = runSetupMarker
	refused := func(w *httptest.ResponseRecorder) bool { return strings.Contains(w.Body.String(), vpnIssuerAway) }
	for name, tt := range map[string]struct {
		records *[]string
		refused bool
	}{
		"private":                     {&[]string{"A 10.1.0.5"}, true},
		"private and metadata":        {&[]string{"A 192.168.1.5", "A 169.254.169.254"}, true},
		"no record":                   {&[]string{}, true},
		"IPv6 alone":                  {&[]string{"AAAA 2606:4700::1111"}, true},
		"public":                      {&[]string{"A 1.1.1.1"}, false},
		"public and private":          {&[]string{"A 10.1.0.5", "A 1.1.1.1"}, false},
		"a resolver that is not well": {nil, false},
	} {
		records.Store(tt.records)
		if w := x.call("alice", "POST", "p1/apps/check", check); w.Code != 200 || refused(w) != tt.refused {
			t.Errorf("%s: check %d %s", name, w.Code, w.Body)
		}
		if !tt.refused {
			continue
		}
		if w := x.call("alice", "POST", "p1/cloud", create); w.Code < 400 || w.Code >= 500 || !refused(w) {
			t.Errorf("%s: create %d %s", name, w.Code, w.Body)
		}
		x.noOrder()
	}

	records.Store(&[]string{"A 1.1.1.1"})
	app := x.order(data["values"].(pgdoc.M), false)
	x.running(app)
	records.Store(&[]string{"A 10.1.0.5"})
	if got := x.change(app, "SET_VALUES", pgdoc.M{"values": values(second)}, 400); !strings.Contains(got, vpnIssuerAway) {
		t.Errorf("a new issuer: %s", got)
	}
	// Other settings can still be changed when the provider has moved.
	same := values(first)
	same["prepared"] = false
	x.change(app, "SET_VALUES", pgdoc.M{"values": same}, 202)
	x.running(app)
	records.Store(&[]string{"A 1.1.1.1"})
	x.change(app, "SET_VALUES", pgdoc.M{"values": values(second)}, 202)
	x.running(app)
}

func TestVPNHeadscaleCheck(t *testing.T) {
	x, p, a := newVPNNetworkFixture(t)
	check := func(values map[string]any) appHookChecked {
		t.Helper()
		b := runManifest(t, "vpn-headscale", false, "server")["vpn-headscale"]
		values["networks"] = []any{a.ID}
		out, err := x.h.vpnAppCheck(x.ctx, appHookCheck{Project: p, Service: x.es, Manifest: &b.Manifest, NetworkID: a.ID, Bridge: a.ExternalID, Values: values})
		x.must(err)
		return out
	}
	fields := func(out appHookChecked) (got []string) {
		for _, problem := range out.Problems {
			got = append(got, problem.Field)
		}
		return
	}
	plain := fields(check(map[string]any{"hostname": "vpn.example.org", "signIn": "none"}))
	out := check(map[string]any{"hostname": "vpn.example.org", "signIn": "oidc", "issuer": "https://10.1.1.5/"})
	if got := fields(out); !slices.Equal(got, append([]string{"issuer"}, plain...)) || out.VPN.RedirectURI != "https://vpn.example.org/dex/callback" {
		t.Errorf("problems %v, callback %q", got, out.VPN.RedirectURI)
	}
}
