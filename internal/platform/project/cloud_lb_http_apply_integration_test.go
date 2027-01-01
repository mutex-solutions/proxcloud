//go:build integration

package project

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

func TestLBHTTPApplyPostgres(t *testing.T) {
	const sentinel = "private-diagnostic.example.org"
	t.Run("cookie only", func(t *testing.T) {
		lb := &loadBalancer{LBSpec: pve.LBSpec{Pools: []pve.LBPool{{SessionPersistence: &pve.LBPersistence{Type: "cookie"}}}}}
		if lb.httpConfigFits("") || lb.httpConfigFits(strings.Repeat("/", 24<<10)) {
			t.Fatal("accepted an empty render or oversized encoded write")
		}
		for _, cause := range []error{pve.ErrLBInstalling, pve.ErrLBPackageBusy, pve.ErrLBPackageDNS, pve.ErrLBNotReady, &net.DNSError{Err: sentinel}} {
			want := pve.LBHoldClass(cause)
			if _, ok := cause.(*net.DNSError); ok {
				want = "guest-agent"
			}
			err := lbPushErr(lb, "301", fmt.Errorf("%s: %w", sentinel, cause))
			if pve.LBHoldClass(err) != want || strings.Contains(err.Error(), sentinel) {
				t.Errorf("lost hold class %s or retained guest text", want)
			}
		}
	})
	t.Run("refusal does not block repair of unchanged policy", func(t *testing.T) {
		x := newCertFixture(t)
		row := x.balancer("abc", "203.0.113.10")
		if _, err := x.h.lbEdit(t.Context(), x.es, row.ExternalID, func(lb *loadBalancer) {
			lb.Listeners[0].Rules = []pve.LBHTTPRule{{Host: "shop.example.org", Action: "fixed", Status: 404}}
		}); err != nil {
			t.Fatal(err)
		}
		x.apply(lbStatusActive)
		base := x.row("abc")
		if !base.Converged {
			t.Fatal("pair did not converge before the outage")
		}
		x.f.set("301", func(g *lbGuest) { g.haproxy, g.applyFails = false, "no space left on device" })
		x.f.set("302", func(g *lbGuest) { g.haproxy = false })
		x.apply(lbStatusError)
		x.f.set("302", func(g *lbGuest) {
			if !g.serving() || lbHash(g.loaded) != base.Appliances[1].HAProxyHash {
				t.Fatal("appliance 302 did not resume serving its recorded configuration")
			}
		})
	})
	for _, ha := range []bool{false, true} {
		t.Run(fmt.Sprintf("last rule removed, ha=%t", ha), func(t *testing.T) {
			ctx := t.Context()
			x := newCertFixture(t)
			row := x.balancer("abc", "203.0.113.10")
			var logged bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			defer slog.SetDefault(before)
			pending := x.pending("pending", lbCertIssuing)
			if _, err := x.h.lbEdit(ctx, x.es, row.ExternalID, func(lb *loadBalancer) {
				if !ha {
					lb.HA, lb.Appliances, lb.VIPs = false, nil, nil
				}
				lb.Listeners[0].Rules = []pve.LBHTTPRule{{Host: "shop.example.org", Action: "fixed", Status: 404}}
				lb.Listeners = append(lb.Listeners, pve.LBListener{Protocol: "https", Port: 443, Pool: "web", Certificates: []string{pending}})
			}); err != nil {
				t.Fatal(err)
			}
			// update saves listeners as the console does, and answers with what the customer reads.
			update := func(listeners ...pve.LBListener) string {
				t.Helper()
				cur, err := x.h.cloud.FindByServiceIDAndExternalID(ctx, x.es.ID, row.ExternalID)
				if err != nil {
					t.Fatal(err)
				}
				read := cur.Data[lbDataKey].(map[string]any)
				raw, err := json.Marshal(map[string]any{"listeners": listeners, "pools": read["pools"],
					"expected": map[string]any{"listeners": read["listeners"], "pools": read["pools"]}})
				if err != nil {
					t.Fatal(err)
				}
				var data map[string]any
				if err := json.Unmarshal(raw, &data); err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				x.h.pveLoadBalancerAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{}, x.proj, x.es, cur, "UPDATE_CONFIG", data)
				if w.Code != http.StatusOK {
					t.Fatalf("update: %d %s", w.Code, w.Body)
				}
				return w.Body.String()
			}
			closed443 := func() {
				t.Helper()
				x.f.mu.Lock()
				defer x.f.mu.Unlock()
				for _, rules := range x.f.rules {
					if slices.ContainsFunc(rules, func(r pve.FirewallRule) bool { return strings.Contains(r.DPort, "443") }) {
						t.Fatal("firewall opened a TLS listener without a certificate")
					}
				}
			}
			x.apply(lbStatusActive)
			closed443()

			// The standby, or the only appliance, refuses the removal while the holder's file is not its own.
			drift := func() {
				if ha {
					x.f.set("302", func(g *lbGuest) { g.file = "changed" })
				}
			}
			holder := x.f.count("302 haproxy reload")
			drift()
			x.f.set("301", func(g *lbGuest) { g.applyFails = sentinel })
			plain := pve.LBListener{Port: 80, Protocol: "http", Pool: "web"}
			https := pve.LBListener{Port: 443, Protocol: "https", Pool: "web", Certificates: []string{pending}}
			if body := update(plain, https); strings.Contains(body, sentinel) || !strings.Contains(body, lbStatusError) {
				t.Fatal("the answer holds the guest's text or no error")
			}
			x.apply(lbStatusError) // a later try keeps the text out too
			if got := x.row("abc"); got.HasHTTPPolicy() || !got.HTTPPolicyServed || got.StatusMessage == "" || strings.Contains(got.StatusMessage, sentinel) {
				t.Fatal("the refused removal reads wrong on the row")
			}
			closed443()
			if ha {
				x.f.set("301", func(g *lbGuest) { g.applyFails, g.upgrading = "", true })
				if _, waiting, err := x.h.lbApplyOnce(ctx, x.es, x.proj, row.ExternalID); err != nil || !waiting {
					t.Fatalf("the removal is not held: waiting=%v %v", waiting, err)
				}
			}
			if x.f.count("302 haproxy reload") != holder {
				t.Fatal("the holder loaded the removal the standby had not taken")
			}
			x.f.set("301", func(g *lbGuest) { g.applyFails, g.upgrading = "", false })
			if !ha { // suspended while the firewall is written: the removal is not loaded
				reloads := x.reloads()
				disable := func(_, path string) {
					if strings.HasSuffix(path, "/firewall/rules") {
						x.status(StatusDisabled)
					}
				}
				x.before.Store(&disable)
				status, waiting, err := x.h.lbApplyOnce(ctx, x.es, x.proj, row.ExternalID)
				x.before.Store(nil)
				if got := x.row("abc"); status != "" || waiting || err != nil || got.Converged || !got.HTTPPolicyServed || x.reloads() != reloads {
					t.Fatalf("suspended during the firewall: status=%q waiting=%v err=%v converged=%v new reloads=%d", status, waiting, err, got.Converged, x.reloads()-reloads)
				}
				x.status(StatusEnabled)
			}
			x.apply(lbStatusActive)
			if ha && x.f.count("302 haproxy reload") != holder+1 {
				t.Fatal("the holder did not take the removal after the standby")
			}
			closed443()

			// Once a configuration without a policy has converged, the row says what the guest says, as for any other.
			update(plain)
			if got := x.row("abc"); !got.Converged || got.HTTPPolicyServed {
				t.Fatalf("after the removal: converged=%v served=%v", got.Converged, got.HTTPPolicyServed)
			}
			if strings.Contains(logged.String(), sentinel) {
				t.Fatal("the guest's text is in the log")
			}
			x.f.set("301", func(g *lbGuest) { g.applyFails = sentinel })
			plain.Port = 81
			if body := update(plain); !strings.Contains(body, sentinel) {
				t.Fatal("a load balancer without a policy lost the reason of a refusal")
			}
		})
	}
	for _, ha := range []bool{false, true} {
		t.Run(fmt.Sprintf("ha=%t", ha), func(t *testing.T) {
			ctx := t.Context()
			x := newCertFixture(t)
			row := x.balancer("abc", "203.0.113.10")
			var logged bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			defer slog.SetDefault(before)
			seed := func(lb *loadBalancer) {
				t.Helper()
				lb.Converged = false
				if err := setLBRow(row, lb); err != nil {
					t.Fatal(err)
				}
				if _, err := x.h.cloud.Update(ctx, row); err != nil {
					t.Fatal(err)
				}
			}
			check := func() *loadBalancer {
				t.Helper()
				current, err := x.h.cloud.FindByServiceIDAndExternalID(ctx, x.es.ID, row.ExternalID)
				if err != nil || current == nil {
					t.Fatalf("read balancer: %v", err)
				}
				lb, err := lbOfRow(current)
				if err != nil {
					t.Fatal(err)
				}
				event := newCloudResourceEvent(&user.User{}, x.proj, "CLOUD_RESOURCE_ACTION", "UPDATE_CONFIG", current)
				data, err := json.Marshal([]any{lb.StatusMessage, lb.Appliances, event})
				if err != nil || bytes.Contains(data, []byte(sentinel)) || strings.Contains(logged.String(), sentinel) {
					t.Fatal("private text reached status, audit or logs")
				}
				return lb
			}
			// Use the same guests and database, but add a member or fail one provider call.
			withWire := func(intercept func(http.ResponseWriter, *http.Request) bool) *Handler {
				t.Helper()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !intercept(w, r) {
						x.f.ServeHTTP(w, r)
					}
				}))
				t.Cleanup(srv.Close)
				ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
				if err != nil {
					t.Fatal(err)
				}
				h := x.handler()
				h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
				return h
			}

			lb := x.row("abc")
			if !ha {
				lb.HA, lb.Appliances, lb.VIPs = false, nil, nil
			}
			lb.Listeners[0].Rules = []pve.LBHTTPRule{{Host: sentinel, Action: "fixed", Status: 404}}
			seed(lb)
			// On the first install HAProxy runs before UDP, not in the parallel push.
			x.f.set("301", func(g *lbGuest) { g.applyFails = sentinel })
			x.apply(lbStatusError)
			if got := check(); got.Converged || got.AppliedHash != "" || x.reloads() != 1 {
				t.Fatal("refused first install advanced the rollout")
			}
			x.f.set("301", func(g *lbGuest) { g.applyFails = "" })
			x.apply(lbStatusActive)
			base := check()
			if !base.Converged || base.AppliedHash == "" {
				t.Fatal("valid policy did not converge")
			}
			mark := x.writes()
			unchanged := func(reason string) {
				t.Helper()
				got := check()
				if got.Converged || got.Status != lbStatusError || !strings.Contains(got.StatusMessage, reason) || got.AppliedHash != base.AppliedHash || x.writes() != mark {
					t.Fatalf("%s: expected rejection before any write and no new hash", reason)
				}
				for i, a := range got.Appliances {
					if a.HAProxyHash != base.Appliances[i].HAProxyHash {
						t.Fatal("invalid configuration changed a successful appliance hash")
					}
				}
			}
			// An invalid rule must not even start a stopped appliance.
			bad := x.row("abc")
			bad.Listeners[0].Rules[0].Action = sentinel
			seed(bad)
			x.f.set("301", func(g *lbGuest) { g.stopped = true })
			x.apply(lbStatusError)
			unchanged("invalid")
			x.f.set("301", func(g *lbGuest) { g.stopped = false })

			// The stored member addresses are empty. Only the resolved render is too large.
			memberIP := net.ParseIP(base.PrivateIP).To4()
			memberIP[3] = 250
			if _, err := x.h.publicIPs.col.InsertOne(ctx, &PublicIP{ServiceID: x.es.ID, NetworkID: base.NetworkID, ServerID: "100000", ProjectID: x.proj.ID, NIC: privateNIC, IP: memberIP.String()}); err != nil {
				t.Fatal(err)
			}
			big := x.row("abc")
			big.Listeners[0].Rules[0].Action = "fixed"
			big.Listeners[0].Port = 81
			for i := range 20 {
				if i > 0 {
					big.Pools = append(big.Pools, pve.LBPool{Name: fmt.Sprintf("p%d", i), Protocol: "http", Algorithm: "roundrobin"})
				}
				for j := range 50 {
					big.Pools[i].Members = append(big.Pools[i].Members, pve.LBMember{ServerID: "100000", Port: 10000 + j, Weight: 256})
				}
			}
			seed(big)
			var firewall atomic.Bool
			h := withWire(func(w http.ResponseWriter, r *http.Request) bool {
				if strings.Contains(r.URL.Path, "/firewall/") {
					firewall.Store(true)
				}
				if r.URL.Path != "/api2/json/cluster/resources" {
					return false
				}
				rec := httptest.NewRecorder()
				x.f.ServeHTTP(rec, r)
				var reply struct {
					Data []map[string]any `json:"data"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
					t.Error(err)
				}
				reply.Data = append(reply.Data, map[string]any{"type": "qemu", "vmid": 100000, "pool": "pc-p1"})
				_ = json.NewEncoder(w).Encode(reply)
				return true
			})
			if _, waiting, err := h.lbApplyOnce(ctx, x.es, x.proj, row.ExternalID); err != nil || waiting || firewall.Load() {
				t.Fatal("oversized policy reached firewall or scheduled a retry")
			}
			unchanged("too large")

			// A pending TLS listener stays closed even on a matching HAProxy hash.
			base.Listeners = append(base.Listeners, pve.LBListener{Protocol: "https", Port: 443, Pool: "web", Certificates: []string{x.pending("pending", lbCertIssuing)}})
			seed(base)
			x.apply(lbStatusActive)
			x.apply(lbStatusActive)
			if check().Converged {
				t.Fatal("pending certificate counted as delivered")
			}
			for _, rules := range x.f.rules {
				if slices.ContainsFunc(rules, func(r pve.FirewallRule) bool { return strings.Contains(r.DPort, "443") }) {
					t.Fatal("firewall opened a TLS listener without a certificate")
				}
			}

			base.Listeners = base.Listeners[:1]
			base.Listeners[0].Port = 82
			seed(base)
			// A refused reload must not reach the holder, even if it needs a reload too.
			if ha {
				x.f.set("302", func(g *lbGuest) { g.file = "changed" })
			}
			x.f.set("301", func(g *lbGuest) { g.applyFails = sentinel })
			reloads := x.reloads()
			x.apply(lbStatusError)
			if got := check(); got.Converged || got.AppliedHash != base.AppliedHash || got.StatusMessage == "" || x.reloads() != reloads+1 {
				t.Fatal("refused configuration advanced the rollout")
			}
			x.f.set("301", func(g *lbGuest) { g.applyFails = "" })
			if ha {
				x.f.set("302", func(g *lbGuest) { g.file = g.loaded })
			}
			// A lost push response is a hold. A 4xx is a refusal, never a retry.
			for _, code := range []int{403, 503} {
				h := withWire(func(w http.ResponseWriter, r *http.Request) bool {
					if !strings.HasSuffix(r.URL.Path, "/agent/file-write") {
						return false
					}
					w.WriteHeader(code)
					fmt.Fprintf(w, `{"errors":{"file":%q}}`, sentinel)
					return true
				})
				status, waiting, err := h.lbApplyOnce(ctx, x.es, x.proj, row.ExternalID)
				if err != nil || waiting != (code == 503) || code == 403 && status != lbStatusError || check().Converged || x.reloads() != reloads+1 {
					t.Fatalf("wrong delivery result for HTTP %d", code)
				}
			}
			// Suspend during delivery. A second process must load only the remaining changes.
			if ha {
				x.f.during = map[string]func(){"301": func() { x.status(StatusDisabled) }}
			} else {
				disable := func(_, path string) {
					if strings.HasSuffix(path, "/firewall/rules") {
						x.status(StatusDisabled)
					}
				}
				x.before.Store(&disable)
			}
			if status, waiting, err := x.h.lbApplyOnce(ctx, x.es, x.proj, row.ExternalID); status != "" || waiting || err != nil {
				t.Fatal("apply did not stop with project")
			}
			x.before.Store(nil)
			got := check()
			if got.Converged || got.AppliedHash != base.AppliedHash || ha && got.Appliances[0].HAProxyHash == got.Appliances[1].HAProxyHash || !ha && x.reloads() != reloads+1 {
				t.Fatal("partial delivery marked current or push continued past suspension")
			}
			x.status(StatusEnabled)
			x.h = x.handler()
			reloads = x.reloads()
			x.apply(lbStatusActive)
			current := check()
			if !current.Converged || x.reloads() != reloads+1 {
				t.Fatal("new handler did not finish delivery")
			}

			// A successful hash does not excuse a failed read or firewall update.
			current.Listeners[0].SourceRanges = []string{"192.0.2.1/32"}
			seed(current)
			var servingFault atomic.Bool
			fail := withWire(func(w http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/agent/exec-status") && servingFault.Swap(false) {
					fmt.Fprintf(w, `{"data":{"exited":1,"exitcode":1,"out-data":%q,"err-data":%q}}`, sentinel, sentinel)
					return true
				}
				_ = r.ParseForm()
				if !strings.Contains(strings.Join(r.Form["command"], " "), "show stat") && !strings.HasSuffix(r.URL.Path, "/firewall/rules") {
					return false
				}
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(w, `{"errors":{"detail":%q}}`, sentinel)
				return true
			})
			if _, _, err := fail.lbApplyOnce(ctx, x.es, x.proj, row.ExternalID); err == nil || strings.Contains(err.Error(), sentinel) || check().Converged {
				t.Fatal("firewall failure hidden or returned provider diagnostics")
			}
			if !ha {
				servingFault.Store(true)
				status, _, err := fail.lbApplyOnce(ctx, x.es, x.proj, row.ExternalID)
				if status != lbStatusDown || err == nil || strings.Contains(err.Error(), sentinel) || check().Converged {
					t.Fatal("unexpected serving check result")
				}
			}
			w := httptest.NewRecorder()
			fail.pveLoadBalancerAction(w, httptest.NewRequest(http.MethodPost, "/", nil), nil, x.proj, x.es, row, "GET_HEALTH", nil)
			if w.Code != http.StatusConflict || strings.Contains(w.Body.String(), sentinel) {
				t.Fatal("unexpected health error response")
			}
			x.apply(lbStatusActive)
			if !check().Converged || x.reloads() != reloads+1 {
				t.Fatal("source-only retry did not converge without a reload")
			}
			if ha {
				current.Listeners[0].Port++
				current.Listeners = append(current.Listeners, pve.LBListener{Port: 53, Protocol: "udp", Pool: "dns"})
				current.Pools = append(current.Pools, pve.LBPool{Name: "dns", Protocol: "udp", Algorithm: "roundrobin",
					Members: []pve.LBMember{{ServerID: "100000", Port: 53}}})
				seed(current)
				x.f.set("301", func(g *lbGuest) { g.lvsFails = sentinel })
				status, _, err := h.lbApplyOnce(ctx, x.es, x.proj, row.ExternalID)
				got := check()
				if err != nil || status != lbStatusError || got.Converged || x.f.count("301 lvs reload") != 1 || x.reloads() != reloads+2 {
					t.Fatalf("concurrent refusal: status=%q err=%T converged=%v HAProxy reloads=%d UDP reloads=%d", status, err, got.Converged, x.reloads()-reloads-1, x.f.count("301 lvs reload"))
				}
			}
		})
	}
}
