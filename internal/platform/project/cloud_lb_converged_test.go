package project

import (
	"slices"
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

// New listeners and a keepalived update that waits on the standby (lab: the row said "pending" for minutes, until the
// services sync). The pass that brings the listeners restarts the standby after both appliances took them, never the
// holder. A restart that cannot be done now is asked for again, and holds neither the listeners nor converged up.
func TestLBNewListenersWithAnUpdateOnTheStandby(t *testing.T) {
	h, f, es, lb := lbApplyFixture(t)
	cr := &cloud.CloudResource{}
	apply := func(port int) {
		t.Helper()
		if port != 0 {
			lb.Listeners = append(lb.Listeners, pve.LBListener{Port: port, Pool: "web"})
			lb.Converged = false // UPDATE_CONFIG invalidates before the apply
		}
		if err := h.lbApplyLocked(t.Context(), es, &Project{ID: "p1"}, cr, lb); err != nil {
			t.Fatal(err)
		}
		if err := setLBRow(cr, lb); err != nil {
			t.Fatal(err)
		}
	}
	apply(0)
	if f.guests["301"].box == nil {
		t.Skip("the guest state script requires a POSIX shell")
	}
	stale := func(vm string) { lbStaleKeepalived(f, vm) }
	stale("301") // the standby
	keepalived := f.count("301 keepalived reload") + f.count("302 keepalived reload")
	reloads, mark := f.count("302 haproxy reload"), len(f.log)
	apply(81)
	if !lb.Converged || lb.recheck || lb.Status != lbStatusActive || lb.StatusMessage != "" || f.count("301 refresh standby") != 1 {
		t.Fatalf("one look: converged=%v again=%v %s %q %v", lb.Converged, lb.recheck, lb.Status, lb.StatusMessage, f.log[mark:])
	}
	if f.count("302 haproxy reload") != reloads+1 || f.first("301 refresh standby") < mark || f.log[len(f.log)-1] != "301 refresh standby" {
		t.Fatalf("the standby restarted before the holder had the listeners: %v", f.log[mark:])
	}
	if got := f.count("301 keepalived reload") + f.count("302 keepalived reload"); got != keepalived {
		t.Fatalf("a new listener pushed keepalived's file: %v", f.log[mark:])
	}

	// A package is still being configured: the update waits, the listeners do not, and the platform looks again.
	stale("301")
	f.set("301", func(g *lbGuest) { g.keepsOld = true })
	apply(82)
	if !lb.Converged || !lb.recheck || lb.waiting || !strings.Contains(lb.StatusMessage, "pending on VM 301, which does not hold the address") ||
		!strings.Contains(lb.StatusMessage, lbRetrySays()) || strings.Contains(strings.ToLower(lb.StatusMessage), "replace") {
		t.Fatalf("a refresh that waits: converged=%v again=%v waiting=%v %q", lb.Converged, lb.recheck, lb.waiting, lb.StatusMessage)
	}
	f.set("301", func(g *lbGuest) { g.keepsOld = false })
	apply(0)
	if !lb.Converged || lb.recheck || lb.StatusMessage != "" {
		t.Fatalf("the next look: converged=%v again=%v %q", lb.Converged, lb.recheck, lb.StatusMessage)
	}

	// A role the guest does not say now is no holder's and no standby's: nothing is restarted, and it is asked again.
	stale("301")
	done := f.count("301 refresh standby")
	f.set("301", func(g *lbGuest) { g.role = "" })
	apply(0)
	if f.count("301 refresh standby") != done || !lb.recheck || strings.Contains(lb.StatusMessage, "VM 301, which holds") {
		t.Fatalf("an unknown role: again=%v %q %v", lb.recheck, lb.StatusMessage, f.log[mark:])
	}
	f.set("301", func(g *lbGuest) { g.role = "BACKUP" })
	apply(0)
	if f.count("301 refresh standby") != done+1 || lb.recheck || !lb.Converged {
		t.Fatalf("once the role is known: again=%v %q", lb.recheck, lb.StatusMessage)
	}

	// A standby that gives no answer after its restart, or after the holder's push, is asked again. What it said before is
	// no ground for a restart.
	for name, c := range map[string]struct {
		port, refreshes int
		lose            func()
	}{
		"after its restart": {0, 1, func() { f.set("301", func(g *lbGuest) { g.loseReload = true }) }},
		"after the holder's push": {85, 0, func() {
			f.during = map[string]func(){"302": func() { f.set("301", func(g *lbGuest) { g.agentDown = true }) }}
		}},
	} {
		stale("301")
		done = f.count("301 refresh standby")
		c.lose()
		apply(c.port)
		if f.count("301 refresh standby") != done+c.refreshes || !lb.recheck || lb.waiting || lb.Converged || lb.Appliances[0].Reason != lbReasonNoAnswer {
			t.Fatalf("no answer %s: again=%v waiting=%v converged=%v %+v", name, lb.recheck, lb.waiting, lb.Converged, lb.Appliances)
		}
		f.set("301", func(g *lbGuest) { g.agentDown = false })
		if apply(0); f.count("301 refresh standby") != done+1 || lb.recheck || !lb.Converged || lb.StatusMessage != "" {
			t.Fatalf("an answer again %s: again=%v converged=%v %q", name, lb.recheck, lb.Converged, lb.StatusMessage)
		}
	}

	// Both have it: the standby is refreshed, the holder keeps the address and its notice, and no retry is asked for.
	stale("301")
	stale("302")
	apply(83)
	if !lb.Converged || lb.recheck || f.count("302 refresh standby") != 0 || !lb.Appliances[1].HoldsVIP ||
		!strings.Contains(lb.StatusMessage, "pending on VM 302, which holds the address") || strings.Contains(lb.StatusMessage, "301") ||
		strings.Contains(strings.ToLower(lb.StatusMessage), "replace") {
		t.Fatalf("an update on both: converged=%v again=%v %q", lb.Converged, lb.recheck, lb.StatusMessage)
	}
}

// The restart goes by what both appliances say after the pushes. A holder that lost its role meanwhile serves nobody, and
// the standby is about to take the address: it is left alone, whichever of the two the pass had pushed.
func TestLBNoStandbyRestartWhenThePushCostTheHolderItsRole(t *testing.T) {
	for _, pushed := range []string{"302", "301"} {
		t.Run("pushed "+pushed, func(t *testing.T) {
			h, f, es, lb := lbApplyFixture(t)
			apply := func() {
				t.Helper()
				if err := h.lbApplyPair(t.Context(), es, &Project{ID: "p1"}, &cloud.CloudResource{}, lb); err != nil {
					t.Fatal(err)
				}
			}
			apply()
			if f.guests["301"].box == nil {
				t.Skip("the guest state script requires a POSIX shell")
			}
			lbStaleKeepalived(f, "301")
			if pushed == "302" {
				lb.Listeners = append(lb.Listeners, pve.LBListener{Port: 81, Pool: "web"}) // both, the holder last
			} else {
				f.set("301", func(g *lbGuest) { g.file = "edited by hand" }) // the standby alone: the holder is not read after a push
			}
			f.during = map[string]func(){pushed: func() { f.set("302", func(g *lbGuest) { g.role, g.holds = "FAULT", false }) }}
			apply()
			if f.during[pushed] != nil || f.count("301 refresh standby") != 0 || !lb.recheck || lb.Converged || lb.Appliances[1].Role != "FAULT" {
				t.Fatalf("again=%v converged=%v %+v %v", lb.recheck, lb.Converged, lb.Appliances, f.log)
			}
			// It took the address: it is the holder now, and its update waits for the address to move.
			f.set("301", func(g *lbGuest) { g.role, g.holds = "MASTER", true })
			f.set("302", func(g *lbGuest) { g.role = "BACKUP" })
			apply()
			if f.count("301 refresh standby") != 0 || lb.recheck || !lb.Converged || !strings.Contains(lb.StatusMessage, "pending on VM 301, which holds the address") {
				t.Fatalf("after the move: again=%v converged=%v %q", lb.recheck, lb.Converged, lb.StatusMessage)
			}
		})
	}
}

// Roles that are not clear are looked at again by the platform, with an update that waits and without one: nothing else may
// look before the next services sync. Nobody is called the holder on half of the evidence.
func TestLBUnclearRolesAreAskedAgain(t *testing.T) {
	for _, c := range []struct {
		name, role301, role302 string
		holds301, holds302     bool
		stale                  string
	}{
		{"unknown standby", "", "MASTER", false, true, ""},
		{"unknown holder", "BACKUP", "", false, true, "302"},
		{"unknown, no address", "BACKUP", "", false, false, ""},
		{"master without the address", "BACKUP", "MASTER", false, false, "302"},
		{"standby with the address", "BACKUP", "MASTER", true, true, "301"},
		{"no holder", "BACKUP", "BACKUP", false, false, ""},
		{"the holder failed", "BACKUP", "FAULT", false, false, ""},
		{"two holders", "MASTER", "MASTER", true, true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, f, es, lb := lbApplyFixture(t)
			apply := func() {
				t.Helper()
				if err := h.lbApplyPair(t.Context(), es, &Project{ID: "p1"}, &cloud.CloudResource{}, lb); err != nil {
					t.Fatal(err)
				}
			}
			apply()
			if lb.recheck || !lb.Converged {
				t.Fatalf("control: again=%v converged=%v", lb.recheck, lb.Converged)
			}
			if c.stale != "" {
				if f.guests[c.stale].box == nil {
					t.Skip("the guest state script requires a POSIX shell")
				}
				lbStaleKeepalived(f, c.stale)
			}
			f.set("301", func(g *lbGuest) { g.role, g.holds = c.role301, c.holds301 })
			f.set("302", func(g *lbGuest) { g.role, g.holds = c.role302, c.holds302 })
			apply()
			if !lb.recheck || lb.Converged || f.count("301 refresh standby")+f.count("302 refresh standby") != 0 {
				t.Fatalf("again=%v converged=%v %q %v", lb.recheck, lb.Converged, lb.StatusMessage, f.log)
			}
			if c.stale != "" && (!strings.Contains(lb.StatusMessage, "pending on VM "+c.stale+", whose role is not clear now") ||
				!strings.Contains(lb.StatusMessage, lbRetrySays()) || strings.Contains(lb.StatusMessage, "which holds the address")) {
				t.Fatalf("%q", lb.StatusMessage)
			}
			f.set("301", func(g *lbGuest) { g.role, g.holds = "BACKUP", false })
			f.set("302", func(g *lbGuest) { g.role, g.holds = "MASTER", true })
			if apply(); lb.recheck || !lb.Converged {
				t.Fatalf("clear again: again=%v converged=%v %q", lb.recheck, lb.Converged, lb.StatusMessage)
			}
		})
	}
	// A cluster's pair before its first Service has no address to hold: its master is clear without one.
	h, f, es, lb := lbApplyFixture(t)
	lb.Cluster, lb.VIPs, lb.Listeners, lb.Pools = &lbCluster{ID: "c1"}, nil, nil, nil
	for range 2 {
		if err := h.lbApplyPair(t.Context(), es, &Project{ID: "p1"}, &cloud.CloudResource{}, lb); err != nil {
			t.Fatal(err)
		}
		if f.guests["302"].box == nil {
			t.Skip("the guest state script requires a POSIX shell")
		}
		lbStaleKeepalived(f, "302") // for the second pass
	}
	if lb.recheck || !strings.Contains(lb.StatusMessage, "pending on VM 302, which holds the address") {
		t.Fatalf("without an address: again=%v %q", lb.recheck, lb.StatusMessage)
	}
}

// lbStaleKeepalived makes the keepalived of an appliance run a file that an upgrade replaced.
func lbStaleKeepalived(f *pairWire, vm string) {
	f.set(vm, func(g *lbGuest) {
		g.box.Write("/run/keepalived.pid", "42\n")
		g.box.Write("/proc/42/maps", "0000 r-xp 0000 00:00 42 /usr/sbin/keepalived (deleted)\n")
	})
}

// A change that is in keepalived's own file (another address) reaches the standby first and then the holder, and the
// address stays where it is.
func TestLBKeepalivedChangeGoesToTheStandbyFirst(t *testing.T) {
	h, f, es, lb := lbApplyFixture(t)
	apply := func() {
		t.Helper()
		if err := h.lbApplyPair(t.Context(), es, &Project{ID: "p1"}, &cloud.CloudResource{}, lb); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	mark := len(f.log)
	lb.VIPs = append(lb.VIPs, "203.0.113.11")
	apply()
	log := f.log[mark:]
	standby, holder := slices.Index(log, "301 keepalived reload"), slices.Index(log, "302 keepalived reload")
	if standby < 0 || holder < standby || !lb.Converged || !lb.Appliances[1].HoldsVIP || lb.Appliances[0].HoldsVIP {
		t.Fatalf("standby at %d, holder at %d, converged=%v: %v", standby, holder, lb.Converged, log)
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
