package project

import (
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func TestLBConvergedApply(t *testing.T) {
	for _, ha := range []bool{false, true} {
		t.Run(map[bool]string{true: "pair", false: "single"}[ha], func(t *testing.T) {
			h, f, es, lb := lbApplyFixture(t)
			if !ha {
				lb.HA = false
				lb.Appliances, lb.VIPs = nil, nil
				f.mu.Lock()
				delete(f.guests, "302")
				f.mu.Unlock()
			}
			cr := &cloud.CloudResource{}
			apply := func(want bool) {
				t.Helper()
				if err := h.lbApplyLocked(t.Context(), es, &Project{ID: "p1"}, cr, lb); err != nil {
					t.Fatal(err)
				}
				if err := setLBRow(cr, lb); err != nil {
					t.Fatal(err)
				}
				if got := cr.Data[lbDataKey].(map[string]any)["converged"]; got != want {
					t.Fatalf("converged=%v want=%v: %+v", got, want, lb)
				}
				var err error
				if lb, err = lbOfRow(cr); err != nil {
					t.Fatal(err)
				}
			}
			apply(true)
			if !ha {
				lb.Listeners[0].SourceRanges = []string{"192.0.2.1/32"}
				lb.Converged = false // UPDATE_CONFIG invalidates before the apply
				apply(true)
				if rules := f.rules["301"]; len(rules) != 1 || rules[0].Source == "" {
					t.Fatalf("source-only change certified without a firewall update: %+v", rules)
				}
			}
			vm := "301"
			if ha {
				vm = "302"
			}
			f.set(vm, func(g *lbGuest) { g.upgrading = true })
			lb.Listeners = append(lb.Listeners, pve.LBListener{Port: 81, Pool: "web"})
			if err := setLBRow(cr, lb); err != nil || lb.Converged {
				t.Fatalf("new config inherited proof: %v", err)
			}
			apply(false)
			if lb.Status != lbStatusActive {
				t.Fatalf("need ACTIVE control, got %s", lb.Status)
			}
			f.set(vm, func(g *lbGuest) { g.upgrading = false })
			apply(true)
			f.set(vm, func(g *lbGuest) { g.agentDown = true })
			apply(false)
		})
	}
}

// A package update that waits for a switch is a notice: both appliances took the configuration.
func TestLBConvergedWithAPendingUpdate(t *testing.T) {
	h, f, es, lb := lbApplyFixture(t)
	cr := &cloud.CloudResource{}
	apply := func() {
		t.Helper()
		if err := h.lbApplyLocked(t.Context(), es, &Project{ID: "p1"}, cr, lb); err != nil {
			t.Fatal(err)
		}
		if err := setLBRow(cr, lb); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	if !lb.Converged {
		t.Fatalf("control: %+v", lb)
	}
	box := f.guests["302"].box // holds the address
	if box == nil {
		t.Skip("the guest state script requires a POSIX shell")
	}
	box.Write("/run/keepalived.pid", "42\n")
	box.Write("/proc/42/maps", "0000 r-xp 0000 00:00 42 /usr/lib/x86_64-linux-gnu/libcrypto.so.3 (deleted)\n")
	lb.Listeners = append(lb.Listeners, pve.LBListener{Port: 81, Pool: "web"})
	lb.Converged = false // UPDATE_CONFIG invalidates before the apply
	apply()
	if lb.Status != lbStatusActive || !strings.Contains(lb.StatusMessage, "pending on VM 302") || !lb.Converged {
		t.Fatalf("%s %q converged=%v", lb.Status, lb.StatusMessage, lb.Converged)
	}
	f.set("302", func(g *lbGuest) { g.upgrading = true }) // a change that waits still holds it back
	lb.Listeners = append(lb.Listeners, pve.LBListener{Port: 82, Pool: "web"})
	apply()
	if lb.Status != lbStatusActive || !strings.Contains(lb.StatusMessage, "pending on VM 302") || lb.Converged {
		t.Fatalf("held: %s %q converged=%v", lb.Status, lb.StatusMessage, lb.Converged)
	}
}

func TestLBConvergedEvidence(t *testing.T) {
	h, _, es, lb := lbApplyFixture(t)
	cr := &cloud.CloudResource{}
	if err := h.lbApplyPair(t.Context(), es, &Project{ID: "p1"}, cr, lb); err != nil || !lb.Converged {
		t.Fatalf("control: %v %+v", err, lb)
	}
	if err := setLBRow(cr, lb); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*loadBalancer){
		"one missing":    func(l *loadBalancer) { l.Appliances = l.Appliances[:1] },
		"duplicate":      func(l *loadBalancer) { l.Appliances[1].ServerID = l.Appliances[0].ServerID },
		"stale config":   func(l *loadBalancer) { l.Appliances[0].HAProxyHash = "old" },
		"stale UDP":      func(l *loadBalancer) { l.Appliances[0].LVSHash = "old" },
		"pending cert":   func(l *loadBalancer) { l.Listeners[0].Certificates = []string{"cert"} },
		"member missing": func(l *loadBalancer) { l.Pools[0].Members = []pve.LBMember{{Missing: true}} },
		"held":           func(l *loadBalancer) { l.HeldSince = "now" },
		"replacement":    func(l *loadBalancer) { l.Replacing = "now" },
		"split brain":    func(l *loadBalancer) { l.Appliances[0].HoldsVIP = true },
		"legacy":         func(l *loadBalancer) { l.Converged = false },
	} {
		t.Run(name, func(t *testing.T) {
			l, err := lbOfRow(cr)
			if err != nil {
				t.Fatal(err)
			}
			edit(l)
			if err := setLBRow(&cloud.CloudResource{}, l); err != nil || l.Converged {
				t.Fatalf("unverified row: %v %+v", err, l)
			}
		})
	}
}
