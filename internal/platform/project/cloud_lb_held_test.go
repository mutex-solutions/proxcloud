package project

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func TestLBPairRefreshesOnlyTheStandby(t *testing.T) {
	h, f, es, lb := lbApplyFixture(t)
	apply := func() {
		t.Helper()
		if err := h.lbApplyPair(context.Background(), es, &Project{ID: "p1"}, &cloud.CloudResource{}, lb); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	box := f.guests["302"].box
	if box == nil {
		t.Skip("the guest state script requires a POSIX shell")
	}
	box.Write("/run/keepalived.pid", "42\n")
	box.Write("/proc/42/maps", "0000 r-xp 0000 00:00 42 /usr/sbin/keepalived (deleted)\n")
	apply()
	if lb.Status != lbStatusActive || lb.waiting || !strings.Contains(lb.StatusMessage, "pending on VM 302") || f.count("302 refresh standby") != 0 {
		t.Fatalf("an update on the holder must be visible without disturbing service: %s %q %v", lb.Status, lb.StatusMessage, f.log)
	}
	f.set("302", func(g *lbGuest) { g.role, g.holds = "BACKUP", false })
	apply()
	if f.count("302 refresh standby") != 0 {
		t.Fatal("refreshed without a confirmed holder")
	}
	f.set("301", func(g *lbGuest) { g.role, g.holds = "MASTER", true })
	apply()
	box.Remove("/proc/42/maps")
	apply()
	if f.count("302 refresh standby") != 1 || lb.Status != lbStatusActive || lb.StatusMessage != "" {
		t.Fatalf("after the handover: %s %q %v", lb.Status, lb.StatusMessage, f.log)
	}
}

// A pair takes a change while the image's package manager runs, and waits in one case only (drill R3-F1 and R2b-1 of
// v0.11.1-rc.2). The guests' ready check runs as its own text (pairWire.readyCheck). Shown:
//   - apt runs on both appliances, whose packages are installed: the change is loaded on both, the standby first;
//   - dpkg is at work on HAProxy's own package on the appliance that holds the address: the standby takes the change,
//     the holder is up on the config its row records, and the row reads ACTIVE with what waits and why;
//   - on both: nothing is pushed, both are up, the row is not DOWN, its hash stays what is served, and GET_HEALTH
//     answers;
//   - on the standby alone: the holder is not pushed ahead of it, until the retry window is over;
//   - the same after a fault of Proxmox that outlasted the window: the window is of a held push alone.
func TestLBPairTakesAChangeWhileAptRuns(t *testing.T) {
	ctx := context.Background()
	h, f, es, lb := lbApplyFixture(t)
	proj, cr := &Project{ID: "p1"}, &cloud.CloudResource{}
	port := 80
	// change adds a listener and applies; it answers what the pass wrote.
	change := func() []string {
		t.Helper()
		port++
		lb.Listeners = append(lb.Listeners, pve.LBListener{Port: port, Pool: "web"})
		f.mu.Lock()
		mark := len(f.log)
		f.mu.Unlock()
		if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		return append([]string(nil), f.log[mark:]...)
	}
	reloads := func(wrote []string) string {
		var out []string
		for _, l := range wrote {
			if strings.HasSuffix(l, " haproxy reload") {
				out = append(out, strings.TrimSuffix(l, " haproxy reload"))
			}
		}
		return strings.Join(out, ",")
	}
	if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil || lb.Status != lbStatusActive {
		t.Fatalf("first apply: %s %v", lb.Status, err)
	}
	standby, holder := &lb.Appliances[0], &lb.Appliances[1]

	// 1. Ubuntu's apt timer on both appliances. With the ready check of v0.11.1-rc.2 both were "busy".
	for _, vm := range []string{"301", "302"} {
		f.set(vm, func(g *lbGuest) { g.aptRunning = true })
	}
	if got := reloads(change()); got != "301,302" {
		t.Fatalf("a change while apt runs was loaded on %q, want the standby 301 then the holder 302", got)
	}
	if lb.Status != lbStatusActive || lb.StatusMessage != "" || lb.AppliedHash != lbHash(lbRender(lb)) || lb.waiting || lb.HeldSince != "" {
		t.Fatalf("after a change while apt runs: %s %q, waiting %v", lb.Status, lb.StatusMessage, lb.waiting)
	}

	// 2. dpkg is at work on HAProxy's own package on the holder: the one case that waits.
	f.set("302", func(g *lbGuest) { g.upgrading = true })
	if got := reloads(change()); got != "301" {
		t.Fatalf("with the holder's HAProxy package being upgraded the change was loaded on %q, want 301 alone", got)
	}
	if holder.State != lbAppUp || !lbAppWaits(*holder) || !strings.Contains(holder.Reason, "its package manager is at work on a package the load balancer runs") {
		t.Fatalf("the holder that waits: %+v", *holder)
	}
	if lb.Status != lbStatusActive || !lb.waiting || lb.HeldSince == "" ||
		!strings.Contains(lb.StatusMessage, "A change waits (appliance 302: a change is not loaded on it yet: its package manager is at work") ||
		!strings.HasSuffix(lb.StatusMessage, "; "+lbRetrySays()+".") || strings.Contains(lb.StatusMessage, "half a minute") {
		t.Fatalf("the row while the holder waits: %s %q, waiting %v since %q", lb.Status, lb.StatusMessage, lb.waiting, lb.HeldSince)
	}
	f.set("302", func(g *lbGuest) { g.upgrading = false })
	if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil || lb.Status != lbStatusActive || lb.StatusMessage != "" || lb.waiting || lb.HeldSince != "" || holder.Reason != "" {
		t.Fatalf("the pass after the upgrade: %s %q %v, holder %+v", lb.Status, lb.StatusMessage, err, *holder)
	}

	// 3. On both (the lab's R2b-1, where the row read DOWN "No appliance answers" while both served).
	for _, vm := range []string{"301", "302"} {
		f.set(vm, func(g *lbGuest) { g.upgrading = true })
	}
	served := lb.AppliedHash
	if wrote := change(); strings.Contains(strings.Join(wrote, "\n"), " write ") || reloads(wrote) != "" { // the firewall rule of the new port is no file
		t.Fatalf("with both appliances held the pass wrote %v", wrote)
	}
	if lb.Status != lbStatusActive || standby.State != lbAppUp || holder.State != lbAppUp || lb.AppliedHash != served ||
		!strings.Contains(lb.StatusMessage, "appliance 301: a change is not loaded on it yet: its package manager") ||
		!strings.Contains(lb.StatusMessage, "appliance 302: a change is not loaded on it yet: appliance 301 takes every change first") {
		t.Fatalf("both appliances held: %s %q, %+v, row hash moved %v", lb.Status, lb.StatusMessage, lb.Appliances, lb.AppliedHash != served)
	}
	out, herr := h.lbPairHealth(ctx, es, proj, lb)
	if herr != nil {
		t.Fatalf("GET_HEALTH while both appliances wait: %v", herr)
	}
	if apps := out["appliances"].([]lbAppliance); apps[0].State != lbAppUp || apps[1].State != lbAppUp || !apps[1].HoldsVIP {
		t.Fatalf("GET_HEALTH while both appliances wait lists %+v", apps)
	}
	// It answers from the appliance that holds the address, and names the listener of the change as not loaded yet.
	if nl, _ := out["notLoaded"].([]string); len(nl) != 1 || nl[0] != "83" {
		t.Fatalf("GET_HEALTH while both appliances wait: %+v", out)
	}

	// 4. The standby alone is held: the holder is not pushed ahead of it (the lab: the holder got the change 21 s
	// before the standby), until the retry window is over. Then the holder goes ahead, as beside a standby that
	// is down.
	f.set("302", func(g *lbGuest) { g.upgrading = false })
	if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil {
		t.Fatal(err)
	}
	if f.guests["302"].loaded == lbRender(lb) || !lbAppWaits(*holder) || !strings.Contains(holder.Reason, "appliance 301 takes every change first and cannot take one now") {
		t.Fatalf("the holder was pushed ahead of a standby that is held: %+v", *holder)
	}
	lb.HeldSince = time.Now().Add(-lbHoldWindow() - time.Second).UTC().Format(time.RFC3339)
	// A pass that ends at Proxmox in between changes nothing of that: the row says what waits, the platform tries again,
	// and the window is as old as it was.
	since := lb.HeldSince
	f.refuse = "GET firewall/rules"
	if err := h.lbApplyPair(ctx, es, proj, cr, lb); err == nil || !lbAppWaits(*holder) || !lbAppWaits(*standby) || !lb.waiting || lb.HeldSince != since ||
		lb.Status != lbStatusActive || !strings.Contains(lb.StatusMessage, "A change waits (appliance 301: ") {
		t.Fatalf("a pass that failed while a change waits: %v, %s %q, waiting %v since %q, %+v", err, lb.Status, lb.StatusMessage, lb.waiting, lb.HeldSince, lb.Appliances)
	}
	f.refuse = ""
	if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil {
		t.Fatal(err)
	}
	if f.guests["302"].loaded != lbRender(lb) || lbAppWaits(*holder) || !lbAppWaits(*standby) || lb.Status != lbStatusActive || !lb.waiting {
		t.Fatalf("after the retry window: %s %q, holder %+v", lb.Status, lb.StatusMessage, *holder)
	}
	f.set("301", func(g *lbGuest) { g.upgrading = false })
	if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil || lb.StatusMessage != "" || lb.waiting || lb.HeldSince != "" || f.guests["301"].loaded != lbRender(lb) {
		t.Fatalf("once the standby takes it: %s %q %v", lb.Status, lb.StatusMessage, err)
	}

	// 5. A change is saved while Proxmox refuses its firewall rule, for longer than the window. That is no push the standby
	// held: when the rule is taken again and the standby is busy, the holder waits, and the window begins there.
	f.refuse = "GET firewall/rules"
	lb.Listeners = append(lb.Listeners, pve.LBListener{Port: port + 1, Pool: "web"})
	if err := h.lbApplyPair(ctx, es, proj, cr, lb); err == nil || !lb.waiting {
		t.Fatalf("a change during a fault: %v, waiting %v", err, lb.waiting)
	}
	if since, err := time.Parse(time.RFC3339, lb.HeldSince); err == nil {
		lb.HeldSince = since.Add(-lbHoldWindow() - time.Second).Format(time.RFC3339)
	}
	f.refuse = ""
	f.set("301", func(g *lbGuest) { g.upgrading = true })
	if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil {
		t.Fatal(err)
	}
	began, err := time.Parse(time.RFC3339, lb.HeldSince)
	if f.guests["302"].loaded == lbRender(lb) || !lbAppWaits(*holder) || !strings.Contains(holder.Reason, "appliance 301 takes every change first and cannot take one now") ||
		err != nil || time.Since(began) >= lbHoldWindow() {
		t.Fatalf("after a fault longer than the window the holder was pushed ahead of a standby that is held: since %q, %+v", lb.HeldSince, *holder)
	}
	f.set("301", func(g *lbGuest) { g.upgrading = false })
	if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil || lb.StatusMessage != "" || lb.waiting || lb.HeldSince != "" || f.guests["302"].loaded != lbRender(lb) {
		t.Fatalf("once both take it: %s %q %v", lb.Status, lb.StatusMessage, err)
	}
}

// A balancer on one VM: a change while apt runs is loaded, and one that waits says what waits and why and asks for
// the platform's own retry.
func TestLBSingleTakesAChangeWhileAptRuns(t *testing.T) {
	ctx := context.Background()
	h, f, es, _ := lbApplyFixture(t)
	f.mu.Lock()
	delete(f.guests, "302")
	f.mu.Unlock()
	proj, cr := &Project{ID: "p1"}, &cloud.CloudResource{}
	lb := &loadBalancer{ID: "abc", Name: "web", Status: lbStatusBuild, NetworkID: "v1", PublicNetworkID: "vmbr1", ServerID: "301",
		PrivateIP: "10.0.0.31", PublicIP: "203.0.113.10",
		LBSpec: pve.LBSpec{Listeners: []pve.LBListener{{Port: 80, Pool: "web"}}, Pools: []pve.LBPool{{Name: "web", Protocol: "http", Algorithm: "roundrobin"}}}}
	apply := func() {
		t.Helper()
		if err := h.lbApplyLocked(ctx, es, proj, cr, lb); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	served := lb.AppliedHash
	if lb.Status != lbStatusActive || served == "" {
		t.Fatalf("first apply: %s", lb.Status)
	}
	f.set("301", func(g *lbGuest) { g.aptRunning = true })
	lb.Listeners = append(lb.Listeners, pve.LBListener{Port: 81, Pool: "web"})
	apply()
	if lb.Status != lbStatusActive || lb.AppliedHash == served || lb.StatusMessage != "" || lb.waiting {
		t.Fatalf("a change while apt runs: %s %q, applied moved %v", lb.Status, lb.StatusMessage, lb.AppliedHash != served)
	}
	served = lb.AppliedHash
	f.set("301", func(g *lbGuest) { g.upgrading = true })
	lb.Listeners = append(lb.Listeners, pve.LBListener{Port: 82, Pool: "web"})
	apply()
	if lb.Status != lbStatusActive || lb.AppliedHash != served || !lb.waiting ||
		!strings.Contains(lb.StatusMessage, "A change waits for the load balancer's VM: its package manager is at work on a package the load balancer runs") ||
		!strings.HasSuffix(lb.StatusMessage, "; "+lbRetrySays()+".") || strings.Contains(lb.StatusMessage, "half a minute") {
		t.Fatalf("a change during an upgrade of HAProxy: %s %q, waiting %v", lb.Status, lb.StatusMessage, lb.waiting)
	}
	f.set("301", func(g *lbGuest) { g.upgrading = false })
	apply()
	if lb.Status != lbStatusActive || lb.AppliedHash == served || lb.StatusMessage != "" || lb.waiting {
		t.Fatalf("the pass after: %s %q", lb.Status, lb.StatusMessage)
	}

	// The VM was off and is started, and a change cannot be loaded for a long time: HAProxy serves the config of before, so
	// the row does not stay on the DOWN of the pass that started the VM.
	served = lb.AppliedHash
	f.set("301", func(g *lbGuest) { g.stopped, g.upgrading = true, true })
	lb.Listeners = append(lb.Listeners, pve.LBListener{Port: 83, Pool: "web"})
	if apply(); lb.Status != lbStatusDown || !strings.Contains(lb.StatusMessage, "starting it") {
		t.Fatalf("the pass that starts the VM: %s %q", lb.Status, lb.StatusMessage)
	}
	if apply(); lb.Status != lbStatusActive || lb.AppliedHash != served || !lb.waiting || !strings.Contains(lb.StatusMessage, "A change waits for the load balancer's VM") {
		t.Fatalf("up again, with a change that is held: %s %q, waiting %v", lb.Status, lb.StatusMessage, lb.waiting)
	}
	// The control: HAProxy did not come up with the VM.
	f.set("301", func(g *lbGuest) { g.stopped = true })
	apply()
	f.set("301", func(g *lbGuest) { g.haproxy = false })
	for range 2 {
		if apply(); lb.Status != lbStatusDown || !lb.waiting || lb.StatusMessage != "HAProxy is not running. The platform is loading the configuration again. "+
			"A change waits for the load balancer's VM: its package manager is at work on a package the load balancer runs; "+lbRetrySays()+"." {
			t.Fatalf("up again without HAProxy: %s %q, waiting %v", lb.Status, lb.StatusMessage, lb.waiting)
		}
	}
	// It runs a config that nobody applied, and listens on every bind of it.
	file := f.guests["301"].file
	f.set("301", func(g *lbGuest) { g.haproxy, g.file, g.loaded = true, "by hand", "by hand" })
	if apply(); lb.Status != lbStatusDown || !strings.HasPrefix(lb.StatusMessage, "HAProxy's configuration file is not the one that was applied. ") {
		t.Fatalf("up again with another config: %s %q", lb.Status, lb.StatusMessage)
	}
	// The same when Proxmox does not take the change's firewall rule. The message of the pass that started the VM goes too.
	f.refuse = "GET firewall/rules"
	for says, change := range map[string]func(*lbGuest){
		"HAProxy is not running. ":                 func(g *lbGuest) { g.haproxy = false },
		"The load balancer's VM does not answer. ": func(g *lbGuest) { g.agentDown = true },
	} {
		f.set("301", func(g *lbGuest) { g.file, g.loaded, g.stopped = file, file, true })
		apply()
		f.set("301", change)
		for range 2 {
			if err := h.lbApplyLocked(ctx, es, proj, cr, lb); err == nil || lb.Status != lbStatusDown || !strings.HasPrefix(lb.StatusMessage, says) {
				t.Fatalf("a rule that cannot be written, want %q: %s %q %v", says, lb.Status, lb.StatusMessage, err)
			}
		}
		f.set("301", func(g *lbGuest) { g.haproxy, g.agentDown = true, false })
	}
	f.set("301", func(g *lbGuest) { g.upgrading = false })
	if err := h.lbApplyLocked(ctx, es, proj, cr, lb); err == nil || lb.Status != lbStatusActive || lb.StatusMessage != "" || lb.AppliedHash != served {
		t.Fatalf("up again, with a rule that cannot be written: %s %q %v", lb.Status, lb.StatusMessage, err)
	}
	f.refuse = ""
	if apply(); lb.Status != lbStatusActive || lb.AppliedHash == served {
		t.Fatalf("once the rule is there: %s %q", lb.Status, lb.StatusMessage)
	}
}

// An appliance that still boots or installs waits for its first configuration, and the platform's own retries go on for it
// as for a change that is held, on a pair and on a balancer of one VM, however old the balancer is. It opens no window
// (HeldSince): the one the appliances behind a held change wait for is a change's alone.
func TestLBFirstInstallIsTriedAgain(t *testing.T) {
	ctx := context.Background()
	long := time.Now().Add(-24 * time.Hour)
	proj, cr := &Project{ID: "p1"}, &cloud.CloudResource{CreatedAt: &long}
	for name, c := range map[string]struct {
		guest  lbGuest
		reason string
	}{
		"boots":                     {lbGuest{agentDown: true}, "it is booting"},
		"installs":                  {lbGuest{}, pve.LBInstallingWhy},
		"package DNS failed":        {lbGuest{aptDNS: true}, pve.LBPackageDNSWhy},
		"waits for the guest's apt": {lbGuest{aptRunning: true}, "its package manager is at work on a package the load balancer runs"},
	} {
		t.Run(name, func(t *testing.T) {
			h, f, es, lb := lbApplyFixture(t)
			lb.Appliances[0].TenantIface, lb.Appliances[0].PublicIface = "", ""
			f.set("301", func(g *lbGuest) { *g = c.guest })
			for range 2 {
				if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil || lb.Status != lbStatusDegraded || lb.Appliances[0].Reason != c.reason || !lb.waiting || lb.HeldSince != "" {
					t.Fatalf("a pair with one appliance ready: %v, %s %q, waiting %v since %q, %+v", err, lb.Status, lb.StatusMessage, lb.waiting, lb.HeldSince, lb.Appliances)
				}
			}
			f.set("301", fresh)
			if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil || lb.Status != lbStatusActive || lb.waiting || lb.HeldSince != "" {
				t.Fatalf("the pair once it is ready: %v, %s %q, waiting %v since %q", err, lb.Status, lb.StatusMessage, lb.waiting, lb.HeldSince)
			}

			f.set("301", func(g *lbGuest) { *g = c.guest })
			one := &loadBalancer{ID: "abc", Name: "web", Status: lbStatusBuild, NetworkID: "v1", PublicNetworkID: "vmbr1", ServerID: "301", PrivateIP: "10.0.0.31", PublicIP: "203.0.113.10"}
			for _, of := range []struct {
				cr     *cloud.CloudResource
				status string
			}{{&cloud.CloudResource{}, lbStatusBuild}, {cr, lbStatusError}} {
				if err := h.lbApplyLocked(ctx, es, proj, of.cr, one); err != nil || one.Status != of.status || !one.waiting {
					t.Fatalf("one VM: %v, %s %q, want %s, waiting %v", err, one.Status, one.StatusMessage, of.status, one.waiting)
				}
				if c.guest.aptDNS && !strings.Contains(one.StatusMessage, pve.LBPackageDNSWhy) {
					t.Fatalf("one VM lost the DNS failure: %s %q", one.Status, one.StatusMessage)
				}
			}
			f.set("301", fresh)
			if err := h.lbApplyLocked(ctx, es, proj, cr, one); err != nil || one.Status != lbStatusActive || one.waiting || one.StatusMessage != "" {
				t.Fatalf("one VM once it is ready: %v, %s %q, waiting %v", err, one.Status, one.StatusMessage, one.waiting)
			}
		})
	}
}

func TestLBPairShowsPackageDNSDuringFirstBuild(t *testing.T) {
	apps := []lbAppliance{{ServerID: "301", State: lbAppBuilding, Reason: pve.LBPackageDNSWhy}, {ServerID: "302", State: lbAppBuilding, Reason: "it is booting"}}
	for stuck, want := range map[bool]string{false: lbStatusBuild, true: lbStatusError} {
		status, msg := lbPairStatus(apps, stuck, false)
		if status != want || !strings.Contains(msg, "appliance 301: "+pve.LBPackageDNSWhy) || !strings.Contains(msg, "appliance 302: it is booting") {
			t.Fatalf("stuck=%v: got %s %q, want %s with each appliance's reason", stuck, status, msg, want)
		}
	}
}

// A pass that cannot bring a pair anything, for as long as an operator needs to mend it, still says how the appliances are:
// the one an earlier pass started is up again, and the row does not keep the DEGRADED of that pass. Nothing is pushed
// after the fault, no address counts as given up, and the pass answers with the error.
func TestLBPairIsReadAfterAFault(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		fault   func(*pairWire, map[string]any)
		mend    func(*pairWire, map[string]any)
		removal bool // the fault comes after the pushes
	}{
		"a rule that cannot be written":    {fault: func(f *pairWire, _ map[string]any) { f.refuse = "GET firewall/rules" }, mend: func(f *pairWire, _ map[string]any) { f.refuse = "" }},
		"a set that cannot be read":        {fault: func(f *pairWire, _ map[string]any) { f.refuse = "GET firewall/ipset" }, mend: func(f *pairWire, _ map[string]any) { f.refuse = "" }},
		"a public network with no gateway": {fault: func(_ *pairWire, pn map[string]any) { pn["gateway"] = "" }, mend: func(_ *pairWire, pn map[string]any) { pn["gateway"] = "203.0.113.1" }},
		"an address that cannot leave its set": {removal: true, fault: func(f *pairWire, _ map[string]any) {
			f.sets["301"], f.refuse = append(f.sets["301"], "203.0.113.99"), "DELETE firewall/ipset/ipfilter-net1/203.0.113.99"
		}, mend: func(f *pairWire, _ map[string]any) { f.refuse = "" }},
	} {
		t.Run(name, func(t *testing.T) {
			h, f, es, lb := lbApplyFixture(t)
			pn := es.Config["network"].(map[string]any)["publicNetworks"].([]any)[0].(map[string]any)
			proj, cr := &Project{ID: "p1"}, &cloud.CloudResource{}
			if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil || lb.Status != lbStatusActive {
				t.Fatalf("first apply: %s %v", lb.Status, err)
			}
			f.set("301", func(g *lbGuest) { g.stopped = true })
			if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil || lb.Status != lbStatusDegraded || lb.Appliances[0].Reason != lbReasonStarting {
				t.Fatalf("the pass that starts the standby: %s %v, %+v", lb.Status, err, lb.Appliances)
			}
			served, mark := lb.AppliedHash, len(f.log)
			c.fault(f, pn)
			for _, change := range []bool{false, true} {
				if change {
					if c.removal {
						break
					}
					lb.Listeners = append(lb.Listeners, pve.LBListener{Port: 81, Pool: "web"})
				}
				err := h.lbApplyPair(ctx, es, proj, cr, lb)
				a, b := lb.Appliances[0], lb.Appliances[1]
				reason, says := "", ""
				if change { // it reached neither appliance, the row says so, and the platform tries again
					reason, says = lbWaitsPrefix+"it is loaded at the next pass", "A change waits (appliance 301: "
				}
				if err == nil || lb.Status != lbStatusActive || a.State != lbAppUp || b.State != lbAppUp || a.HoldsVIP || !b.HoldsVIP || a.Role != "BACKUP" ||
					a.Reason != reason || b.Reason != reason || lb.waiting != change || !strings.HasPrefix(lb.StatusMessage, says) || (says == "") != (lb.StatusMessage == "") ||
					lb.AppliedHash != served || lb.settled || strings.Contains(strings.Join(f.log[mark:], "\n"), " write ") {
					t.Fatalf("change %v: %v, %s %q settled %v, %+v, written %v", change, err, lb.Status, lb.StatusMessage, lb.settled, lb.Appliances, f.log[mark:])
				}
			}
			c.mend(f, pn)
			if err := h.lbApplyPair(ctx, es, proj, cr, lb); err != nil || lb.Status != lbStatusActive || !lb.settled || lb.AppliedHash != lbHash(lbRender(lb)) {
				t.Fatalf("once it is mended: %s %q %v settled %v", lb.Status, lb.StatusMessage, err, lb.settled)
			}
			if c.removal {
				return
			}
			// A pair that never got a configuration, long after its create: it is being built, and its image is not to blame.
			lb.AppliedHash, lb.Appliances = "", []lbAppliance{{ServerID: "301", PrivateIP: "10.0.0.31", State: lbAppDown}, {ServerID: "302", PrivateIP: "10.0.0.32", State: lbAppBuilding}}
			long := time.Now().Add(-24 * time.Hour)
			c.fault(f, pn)
			if err := h.lbApplyPair(ctx, es, proj, &cloud.CloudResource{CreatedAt: &long}, lb); err == nil || lb.Status != lbStatusBuild || lb.Appliances[0].State != lbAppBuilding {
				t.Fatalf("a pair that never got one: %s %q %v, %+v", lb.Status, lb.StatusMessage, err, lb.Appliances)
			}
		})
	}
}

// What a row with a waiting change says of the retries is true at any time, and made of the loop's own figures: with
// the ones a build ships (20 s, six tries) it reads "every 20 s for 2 minutes", and it moves with them. Until
// v0.12.0-rc.1 it said "within half a minute", also after the last retry, when nothing tried again before the next
// sync or change.
func TestLBRetrySaysWhatTheLoopDoes(t *testing.T) {
	every, tries := lbRetryEvery, lbRetryTries
	defer func() { lbRetryEvery, lbRetryTries = every, tries }()
	for _, c := range []struct {
		every time.Duration
		tries int
		want  string
	}{
		{20 * time.Second, 6, "the platform tries again by itself every 20 s for 2 minutes, and after that at the next change, or at the next services sync where the site runs one"},
		{30 * time.Second, 3, "the platform tries again by itself every 30 s for 90 s, and after that at the next change, or at the next services sync where the site runs one"},
		{2 * time.Minute, 5, "the platform tries again by itself every 2 minutes for 10 minutes, and after that at the next change, or at the next services sync where the site runs one"},
	} {
		lbRetryEvery, lbRetryTries = c.every, c.tries
		if got := lbRetrySays(); got != c.want {
			t.Errorf("with %d tries %s apart the row says %q, want %q", c.tries, c.every, got, c.want)
		}
	}
}

// retryEnds collects the log lines of a retry loop that ended with its change still waiting.
type retryEnds struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (c *retryEnds) Enabled(context.Context, slog.Level) bool { return true }
func (c *retryEnds) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *retryEnds) WithGroup(string) slog.Handler            { return c }
func (c *retryEnds) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "the platform's own retries ended") {
		c.mu.Lock()
		c.recs = append(c.recs, r)
		c.mu.Unlock()
	}
	return nil
}

// lines answers the lines so far, each as its level and its attributes in order.
func (c *retryEnds) lines() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, r := range c.recs {
		line := r.Level.String()
		r.Attrs(func(a slog.Attr) bool { line += " " + a.String(); return true })
		out = append(out, line)
	}
	return out
}

// The platform's own retries: one loop per balancer, the first lbRetryEvery after the pass that was held, ended by
// the first pass that leaves nothing waiting and after lbRetryTries of them at the latest. A loop that ends with the
// change still waiting says so in the log, once; one that a pass ended, or that another loop took over from, says nothing.
func TestLBRetryIsBoundedAndSingle(t *testing.T) {
	every, tries := lbRetryEvery, lbRetryTries
	lbRetryEvery, lbRetryTries = 5*time.Millisecond, 3
	defer func() { lbRetryEvery, lbRetryTries = every, tries }()
	logger, ends := slog.Default(), &retryEnds{}
	slog.SetDefault(slog.New(ends))
	defer slog.SetDefault(logger)
	h := &Handler{}
	idle := func(key string) {
		t.Helper()
		for range 400 {
			if _, running := h.lbRetries.Load(key); !running {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("the retries of %s did not end", key)
	}
	var passes atomic.Int32
	var bound atomic.Bool
	still := func(ctx context.Context) bool {
		if _, has := ctx.Deadline(); has {
			bound.Store(true)
		}
		passes.Add(1)
		return true
	}
	h.lbRetry("lb-a", still)
	h.lbRetry("lb-a", still) // one loop per balancer
	idle("lb-a")
	if got := passes.Load(); got != 3 {
		t.Fatalf("a change that keeps waiting was tried %d times, want %d", got, 3)
	}
	// The end with the change still waiting: one WARN line with the key and the number of tries, and nothing else.
	if got := ends.lines(); len(got) != 1 || got[0] != "WARN key=lb-a tries=3" {
		t.Fatalf("retries that ended with the change still waiting logged %q, want one line WARN key=lb-a tries=3", got)
	}
	// A cluster's pass may build an appliance, which takes longer than any bound a retry would set, and a build that
	// is cut off cannot remove its VM: the retry's pass has no deadline, as the sync's and the controller's have none.
	if bound.Load() {
		t.Fatal("a retry's pass was given a deadline")
	}
	passes.Store(0)
	h.lbRetry("lb-a", func(context.Context) bool { return passes.Add(1) < 2 })
	idle("lb-a")
	if got := passes.Load(); got != 2 {
		t.Fatalf("the retries went on after the change was taken: %d passes", got)
	}
	// The control: a pass that ends the wait ends the loop without that line, also when it is the last try.
	passes.Store(0)
	h.lbRetry("lb-b", func(context.Context) bool { return passes.Add(1) < 3 })
	idle("lb-b")
	if got := passes.Load(); got != 3 {
		t.Fatalf("a change taken at the last try was tried %d times, want 3", got)
	}
	if got := ends.lines(); len(got) != 1 {
		t.Fatalf("retries that a pass ended logged that they ended waiting: %q", got)
	}
	// A loop that another one took over from makes no further try, and says nothing.
	passes.Store(0)
	began, goOn := make(chan struct{}), make(chan struct{})
	h.lbRetry("lb-c", func(context.Context) bool { passes.Add(100); began <- struct{}{}; <-goOn; return true })
	<-began
	h.lbRetries.Delete("lb-c") // as lbApplyAgain does
	h.lbRetry("lb-c", still)
	close(goOn)
	idle("lb-c")
	if got := passes.Load(); got != 103 {
		t.Fatalf("a loop took over after the first try of another: %d, want 100 for that one try and 3 for its own", got)
	}
	if got := ends.lines(); len(got) != 2 || got[1] != "WARN key=lb-c tries=3" {
		t.Fatalf("a loop that took over logged %q, want one more line", got)
	}
	if lbHoldWindow() != 10*time.Millisecond {
		t.Fatalf("the hold window is %s, want the time up to the last retry", lbHoldWindow())
	}
}
