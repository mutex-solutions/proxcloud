//go:build integration

package project

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
)

func newVPNRun(t *testing.T) (*appRunFixture, *testApp, *cloud.CloudResource) {
	t.Helper()
	x, _, a := newVPNNetworkFixture(t)
	// The fake router replaces its forwarding list, including existing flows,
	// and only reports healthy when that list matches the installed environment.
	files := runFiles("vpn-tailscale", false, "router")
	files["vpn-tailscale/router/apply"].Data = []byte(`#!/bin/sh
set -e
. etc/proxcloud-app/env
if test -f stub/flow; then
  case " $FORM_NETWORKS " in *" $(cat stub/flow) "*) ;; *) rm stub/flow ;; esac
fi
printf %s "$FORM_NETWORKS" > stub/routes
exit $(cat stub/apply-exit 2>/dev/null || echo 0)
`)
	files["vpn-tailscale/router/health"].Data = []byte(`#!/bin/sh
. etc/proxcloud-app/env
test "$(cat stub/routes)" = "$FORM_NETWORKS"
`)
	catalog, err := apps.Load(files)
	x.must(err)
	x.useVPNBundle(catalog["vpn-tailscale"])
	app := x.order(pgdoc.M{"setup": runSetupMarker, "networks": []string{a.ID}}, false)
	return x, app, a
}

func newPublicVPNRun(t *testing.T) (*appRunFixture, *testApp, *cloud.CloudResource) {
	t.Helper()
	x, _, a := newVPNNetworkFixture(t)
	x.useVPNBundle(runManifest(t, "vpn-headscale", true, "server:public")["vpn-headscale"])
	app := x.order(pgdoc.M{"setup": runSetupMarker, "networks": []string{a.ID}, "hostname": "www.example.org"}, false)
	return x, app, a
}

func (x *appRunFixture) useVPNBundle(b *apps.Bundle) {
	x.appName = b.Manifest.Name
	x.catalog[x.appName] = b
	x.must(x.h.appOffer.Upsert(x.ctx, x.appName, pgdoc.M{"enabled": true}))
	for _, h := range []*Handler{x.h, x.h2} {
		h.appHooks["vpn-networks/"+x.appName] = appHook{
			Check: h.vpnAppCheck, Rules: h.vpnAppRules, BeforeApply: h.vpnBeforeApply, AfterRun: h.vpnAfterRun,
			View: func(ctx context.Context, row *cloud.CloudResource, a *appRow, in *appInstance) (appHookView, error) {
				v, err := h.vpnView(ctx, row, a, in)
				return appHookView{VPN: &v}, err
			},
		}
	}
}

func (x *appRunFixture) vpnSubnets(a *cloud.CloudResource, cidrs ...string) {
	x.t.Helper()
	var subs []pve.SDNSubnet
	for _, c := range cidrs {
		subs = append(subs, vpnTestSubnet(c))
	}
	x.fake.set(func(f *buildFake) { f.reads["/api2/json/cluster/sdn/vnets/net1/subnets"] = subs })
	a.Data = pve.NetworkData("net1", "office", "zone", pve.SubnetDetail(slices.Clone(subs), pve.SDNZone{Zone: "zone", Type: "evpn"}))
	_, err := x.h.cloud.Insert(x.ctx, a)
	x.must(err)
}

func (x *appRunFixture) vpnGrants(uuid string) []string {
	x.px.mu.Lock()
	defer x.px.mu.Unlock()
	var out []string
	for _, r := range x.px.vms[uuid].rules {
		if r["type"] != "out" || r["comment"] == pve.EgressRuleComment || strings.HasPrefix(strAny(r["dest"]), "+guest/") {
			continue
		}
		if r["iface"] != "net0" || r["action"] != "ACCEPT" {
			x.t.Fatalf("unscoped private rule: %v", r)
		}
		out = append(out, strAny(r["dest"]))
	}
	slices.Sort(out)
	return out
}

func TestVPNRunScope(t *testing.T) {
	x, app, a := newVPNRun(t)
	b := x.vpnTestNetwork("p1", "svc", "net2", "zone", "zone", vpnTestSubnet("10.1.2.0/24"))
	x.vpnTestNetwork("p1", "svc", "net3", "zone", "zone", vpnTestSubnet("10.1.3.0/24"))
	first := x.running(app)
	uuid := first.Roles[0].UUID
	if first.VPN == nil || !slices.Equal(first.VPN.AppliedNetworkIDs, []string{a.ID}) || !slices.Equal(first.VPN.AppliedCIDRs, networkCIDRs(a)) || !slices.Equal(x.vpnGrants(uuid), networkCIDRs(a)) {
		t.Fatal("initial scope was not applied")
	}
	g := x.guests()[0].Guest
	g.Stub("flow", networkCIDRs(a)[0])
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"networks": []string{b.ID}}}, 202)
	x.phase(app, "open")
	if _, err := os.Stat(g.Path("stub/flow")); !os.IsNotExist(err) || len(x.vpnGrants(uuid)) != 0 {
		t.Fatal("new route could open before the old grant and established flow were removed")
	}
	x.px.mu.Lock()
	x.px.fail = func(r *http.Request) bool {
		return r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/firewall/rules") && r.PostForm.Get("iface") == "net0"
	}
	x.px.mu.Unlock()
	x.claimDying()
	if s := x.instance(app).Run; s.Phase != "open" || s.VPN == nil || !slices.Equal(s.VPN.CIDRs, networkCIDRs(b)) || !slices.Equal(x.app(app).VPN.AppliedCIDRs, networkCIDRs(a)) {
		t.Fatal("interrupted firewall write changed the last good scope or lost the snapshot")
	}
	x.px.mu.Lock()
	x.px.fail = nil
	x.px.mu.Unlock()
	x.phase(app, "dns")
	g.Stub("routes", "10.1.3.0/24")
	if row := x.step(app); row.Step != "dns" || !slices.Equal(row.VPN.AppliedCIDRs, networkCIDRs(a)) {
		t.Fatal("mismatched guest forwarding was promoted")
	}
	g.Stub("routes", networkCIDRs(b)[0])
	if row := x.running(app); !slices.Equal(row.VPN.AppliedCIDRs, networkCIDRs(b)) || !slices.Equal(x.vpnGrants(uuid), networkCIDRs(b)) {
		t.Fatal("resumed job did not converge to B alone")
	}
	x.px.script("apply-exit", "1")
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"networks": []string{a.ID}}}, 202)
	failed := x.failed(app)
	x.h.vpnQueueDrift(x.ctx)
	if !slices.Equal(failed.VPN.AppliedNetworkIDs, []string{b.ID}) || x.instance(app).Run.JobID != "" || len(x.vpnGrants(uuid)) != 0 {
		t.Fatal("failed guest change advanced applied state, granted A or spun a new job")
	}
}

func TestVPNRunView(t *testing.T) {
	x, app, a := newVPNRun(t)
	x.running(app)
	before := x.px.count()
	view := func(sub string, signIn, warning bool) {
		t.Helper()
		w := x.call(sub, "GET", "p1/apps/"+app.row.ID, nil)
		var got struct{ Data struct{ VPN vpnViewData } }
		x.must(json.Unmarshal(w.Body.Bytes(), &got))
		v := got.Data.VPN
		if w.Code != 200 || v.Mode != "tailscale" || v.AppliedVersion != "1.0.0" || !slices.Equal(v.AppliedCIDRs, networkCIDRs(a)) || v.ExternalCleanup == "" || (v.FirewallWarning != "") != warning || v.CanSignIn != signIn {
			t.Fatalf("incorrect VPN detail for %s: %+v", sub, v)
		}
		if strings.Contains(w.Body.String(), runSetupMarker) || strings.Contains(w.Body.String(), runGuestMarker) || x.px.count() != before {
			t.Fatal("base projection contacted the provider or exposed protected data")
		}
	}
	view("alice", true, false)
	view("reader", false, false)
	// The sign-in works after a failed change too, which may have failed for the want of it.
	x.set("cloudResource", app.row.ID, pgdoc.M{"data.app.status": "FAILED"})
	view("alice", true, false)
	view("reader", false, false)
	x.set("cloudResource", app.row.ID, pgdoc.M{"data.app.status": "DELETING"})
	view("alice", false, false)
	x.set("cloudResource", app.row.ID, pgdoc.M{"data.app.status": "RUNNING"})
	x.set("externalService", "svc", pgdoc.M{"config.firewallEnforced": pgdoc.M{"ok": false, "at": time.Now(), "reason": hookMarker}})
	x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
	view("alice", false, true)
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	x.exec(`UPDATE app_instance SET doc=jsonb_set(doc::jsonb, '{run,jobId}', '"busy"') WHERE id=$1`, app.id)
	view("alice", false, true)
}

func TestVPNRunDrift(t *testing.T) {
	x, app, a := newVPNRun(t)
	first := x.running(app)
	before := x.px.count()
	locked := func() string {
		var stamp string
		x.must(x.db.Pool.QueryRow(x.ctx, `SELECT doc->>'lockedAt' FROM "shedLock" WHERE id=$1`, SDNApplyLockName).Scan(&stamp))
		return stamp
	}
	stamp := locked()
	x.h.vpnQueueDrift(x.ctx)
	if x.px.count() != before || locked() != stamp {
		t.Fatal("equal networks took SDN or read the provider")
	}
	x.vpnSubnets(a, "10.1.1.0/24", "10.1.2.0/24")
	// Change selection and status after the scan, before the app lock.
	x.set("cloudResource", app.row.ID, pgdoc.M{"data.app.values.networks": []string{"other"}})
	x.must(x.h.vpnQueueChanged(x.ctx, "p1", app.row.ID, first))
	x.set("cloudResource", app.row.ID, pgdoc.M{"data.app.values.networks": []string{a.ID}, "data.app.status": "FAILED"})
	x.must(x.h.vpnQueueChanged(x.ctx, "p1", app.row.ID, first))
	if x.instance(app).Run.JobID != "" {
		t.Fatal("queued from a stale selection or status")
	}
	x.set("cloudResource", app.row.ID, pgdoc.M{"data.app.status": "RUNNING"})
	var wg sync.WaitGroup
	for _, h := range []*Handler{x.h, x.h2} {
		wg.Go(func() { h.vpnQueueDrift(x.ctx) })
	}
	wg.Wait()
	if x.px.count() != before || x.instance(app).Run.JobID == "" || x.app(app).Status != "UPDATING" {
		t.Fatal("changed subnet did not queue without a provider read")
	}
	x.phase(app, "apply")
	x.vpnSubnets(a, "10.1.1.0/24", "10.1.2.0/24", "10.1.3.0/24")
	x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
	before = x.px.count()
	x.step(app)
	x.h2.vpnQueueDrift(x.ctx)
	if x.px.count() != before || x.instance(app).Run.HeldAt.IsZero() {
		t.Fatal("suspended job reached the provider")
	}
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	if got := x.running(app).VPN.AppliedCIDRs; !slices.Equal(got, []string{"10.1.1.0/24", "10.1.2.0/24"}) {
		t.Fatalf("mid-run change replaced the frozen scope: %v", got)
	}
	x.must(x.h.vpnQueueChanged(x.ctx, "p1", app.row.ID, first))
	if x.instance(app).Run.JobID != "" {
		t.Fatal("stale candidate overwrote a newer run")
	}
	x.h.vpnQueueDrift(x.ctx)
	if got := x.running(app).VPN.AppliedCIDRs; len(got) != 3 || x.starts() != 3 {
		t.Fatalf("next pass did not catch up exactly once: %v", got)
	}
	// More than one page, with a duplicated primary and reversed subnets.
	x.vpnSubnets(a, "10.1.3.0/24", "10.1.2.0/24", "10.1.1.0/24")
	x.exec(`INSERT INTO "cloudResource" (id,doc)
		SELECT 'copy-'||n, jsonb_set(jsonb_set(doc, '{data,app,id}', to_jsonb('vpn-'||n)), '{externalId}', to_jsonb('app-vpn-'||n))
		FROM "cloudResource", generate_series(1,150) n WHERE id=$1`, app.row.ID)
	x.exec(`INSERT INTO app_instance (id,doc)
		SELECT 'vpn-'||n, jsonb_set(doc,'{rowId}',to_jsonb('copy-'||n)) FROM app_instance, generate_series(1,150) n WHERE id=$1`, app.id)
	stamp, before = locked(), x.px.count()
	x.h.vpnQueueDrift(x.ctx)
	if locked() != stamp || before != x.px.count() {
		t.Fatal("unchanged VPNs contended with network changes")
	}
}

func TestVPNRunDriftStopped(t *testing.T) {
	x, app, a := newVPNRun(t)
	first := x.running(app)
	r := first.Roles[0]
	id, err := strconv.Atoi(r.ServerID)
	x.must(err)
	x.fake.set(func(f *buildFake) { f.vms[id].status = "stopped" })
	x.set("cloudResource", r.ServerRowID, pgdoc.M{"data.server.status": "SHUTOFF"})
	x.vpnSubnets(a, "10.1.1.0/24", "10.1.2.0/24")
	before := x.px.count()
	x.h.vpnQueueDrift(x.ctx)
	x.must(x.h.vpnQueueChanged(x.ctx, "p1", app.row.ID, first)) // stopped after the scan
	if x.instance(app).Run.JobID != "" || x.px.count() != before {
		t.Fatal("queued a repair or contacted the provider for a stopped server")
	}

	// A stale running row can queue a repair, but cannot authorize a start.
	x.set("cloudResource", r.ServerRowID, pgdoc.M{"data.server.status": "ACTIVE"})
	x.h.vpnQueueDrift(x.ctx)
	x.phase(app, "boot")
	if x.step(app).Step != "boot" || x.vm(r.ServerID).status != "stopped" {
		t.Fatal("automatic repair started the stopped VPN")
	}
	x.fake.set(func(f *buildFake) { f.vms[id].status = "running" })
	if !slices.Equal(x.running(app).VPN.AppliedCIDRs, networkCIDRs(a)) {
		t.Fatal("repair did not catch up after the customer started the server")
	}
}

func TestVPNRunDriftFailed(t *testing.T) {
	x, app, a := newPublicVPNRun(t)
	first := x.running(app)
	in := x.instance(app)
	x.vpnSubnets(a, "10.1.1.0/24", "10.1.2.0/24")
	x.px.script("apply-exit", "1")
	x.h.vpnQueueDrift(x.ctx)
	x.failed(app)
	last := x.instance(app).Applied
	if last == nil || len(last.Links) != 1 || last.Bundle != in.Bundle || !reflect.DeepEqual(last.Values, first.Values) ||
		last.KeyID != in.KeyID || !slices.Equal(last.Form, in.Form) || !slices.Equal(last.Generated, in.Generated) {
		t.Fatal("failed network repair lost the working links or certificate inputs")
	}
	x.change(app, "RETRY", nil, 202)
	if !reflect.DeepEqual(x.instance(app).Applied, last) {
		t.Fatal("retry replaced the last working inputs")
	}
}

func TestVPNRunRetryPublicAttach(t *testing.T) {
	x, app, _ := newPublicVPNRun(t)
	x.phase(app, "address")
	allow := x.refuse("cloudResource", "UPDATE", `NEW.doc->>'type'='APP' AND NEW.doc#>>'{data,app,roles,0,publicIp}' <> ''`)
	x.step(app) // net1 is plugged, but the role cannot record its address
	allow()
	x.age(app, appPhases["address"].limit)
	r := x.failed(app).Roles[0]
	x.px.mu.Lock()
	ip := runAddress(x.px.vms[r.UUID].config["ipconfig1"])
	x.px.mu.Unlock()
	if ip == "" || r.PublicIP != "" {
		t.Fatal("expected an interrupted public attach")
	}
	x.change(app, "RETRY", nil, 202)
	x.phase(app, "rules")
	// A matching VM number and IP filter are not evidence of ownership.
	allocation := "svc/internet/" + ip
	x.set("pvePublicIp", allocation, pgdoc.M{"rowId": "other"})
	if x.step(app).Step != "rules" {
		t.Fatal("accepted an address allocated to another server row")
	}
	x.set("pvePublicIp", allocation, pgdoc.M{"rowId": r.ServerRowID})
	if a := x.step(app); a.Step != "boot" || a.Roles[0].PublicIP != "" {
		t.Fatal("retry could not resume the attach or prematurely recorded the address")
	}
	if got := x.running(app).Roles[0]; got.PublicIP != ip || len(got.Addresses) != 2 {
		t.Fatal("retry did not finish the original public attach")
	}
	x.wantCount("public addresses", "pvePublicIp", pgdoc.M{"nic": publicNIC}, 1)
	x.wantCount("billed address", "cloudResource", pgdoc.M{"type": cloud.TypeFloatingIP}, 1)
}

// The attach stops while Proxmox takes no new set of addresses, and the step runs out of time. A retry starts with the
// check of the server's own filter, so the attach must have left that alone.
func TestVPNRunRetryInterruptedFilter(t *testing.T) {
	x, app, _ := newPublicVPNRun(t)
	x.phase(app, "address")
	before := x.app(app).Roles[0]
	x.px.mu.Lock()
	x.px.fail = func(r *http.Request) bool {
		return r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/firewall/ipset")
	}
	x.px.mu.Unlock()
	x.step(app)
	x.px.mu.Lock()
	set := x.px.vms[before.UUID].sets["ipfilter-net0"]
	if set == nil || len(set.entries) != 1 || strings.TrimSuffix(strAny(set.entries[0]["cidr"]), "/32") != before.PrivateIP {
		t.Error("the attach took the private address out of the server's filter")
	}
	if x.px.vms[before.UUID].config["net1"] != "" {
		t.Error("expected an attach that stopped before the public NIC")
	}
	x.px.mu.Unlock()
	if t.Failed() {
		t.FailNow()
	}
	x.age(app, appPhases["address"].limit)
	x.failed(app)
	x.px.mu.Lock()
	x.px.fail = nil
	x.px.mu.Unlock()
	x.change(app, "RETRY", nil, 202)
	if got := x.running(app).Roles[0]; got.UUID != before.UUID || got.PrivateIP != before.PrivateIP || got.PublicIP == "" {
		t.Fatalf("the retry did not finish on the same server: %+v", got)
	}
	x.wantCount("public addresses", "pvePublicIp", pgdoc.M{"nic": publicNIC}, 1)
}

// The address filter of the server is lost already when the customer tries again.
func TestVPNRunRetryLostFilter(t *testing.T) {
	x, app, _ := newPublicVPNRun(t)
	x.phase(app, "address")
	before := x.app(app).Roles[0]
	x.px.mu.Lock()
	x.px.fail = func(r *http.Request) bool {
		return r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/firewall/ipset")
	}
	x.px.mu.Unlock()
	x.step(app)
	x.age(app, appPhases["address"].limit)
	x.failed(app)
	filter := func(set *runSet) {
		x.px.mu.Lock()
		defer x.px.mu.Unlock()
		x.px.fail = nil
		if set == nil {
			delete(x.px.vms[before.UUID].sets, "ipfilter-net0")
		} else {
			x.px.vms[before.UUID].sets["ipfilter-net0"] = set
		}
	}
	x.change(app, "RETRY", nil, 202)
	x.phase(app, "rules")
	for name, set := range map[string]*runSet{
		"the address of something else":       {"proxcloud anti-spoof", []map[string]any{{"cidr": "10.1.1.250"}}},
		"the subnet, made by the operator":    {"ours", []map[string]any{{"cidr": "10.1.1.0/24"}}},
		"nothing in it, made by the operator": {"ours", nil},
	} {
		filter(set)
		was := slices.Clone(set.entries)
		if got := x.step(app); got.Step != "rules" {
			t.Fatalf("accepted a filter with %s", name)
		}
		x.px.mu.Lock()
		if x.px.vms[before.UUID].sets["ipfilter-net0"] != set || !reflect.DeepEqual(set.entries, was) {
			t.Errorf("replaced a filter with %s", name)
		}
		x.px.mu.Unlock()
	}
	filter(nil)
	private := "svc/net1/" + before.PrivateIP
	x.set("pvePublicIp", private, pgdoc.M{"rowId": "other"})
	if got := x.step(app); got.Step != "rules" {
		t.Fatalf("restored an address that is allocated to another server row: %+v", got)
	}
	x.set("pvePublicIp", private, pgdoc.M{"rowId": before.ServerRowID})
	if got := x.step(app); got.Step != "boot" {
		t.Fatalf("the retry did not restore the filter: %+v", got)
	}
	got := x.running(app).Roles[0]
	if got.UUID != before.UUID || got.ServerRowID != before.ServerRowID || got.PrivateIP != before.PrivateIP || got.PublicIP == "" || !slices.Equal(got.Addresses, before.Addresses) {
		t.Fatalf("the retry did not finish on the same server: %+v", got)
	}
	x.wantCount("private addresses", "pvePublicIp", pgdoc.M{"nic": privateNIC}, 1)
	x.wantCount("public addresses", "pvePublicIp", pgdoc.M{"nic": publicNIC}, 1)
}

// The operator changes the address filter of the server after the step for the firewall rules has checked it.
func TestVPNRunAttachKeepsFilter(t *testing.T) {
	x, app, _ := newPublicVPNRun(t)
	x.phase(app, "address")
	r := x.app(app).Roles[0]
	x.px.mu.Lock()
	vm := x.px.vms[r.UUID]
	set := vm.sets["ipfilter-net0"]
	pin := set.entries
	set.entries = append(slices.Clone(pin), map[string]any{"cidr": "10.1.1.250"})
	want := slices.Clone(set.entries)
	x.px.mu.Unlock()
	got := x.step(app)
	x.px.mu.Lock()
	if got.Step != "address" || got.Roles[0].PublicIP != "" || vm.sets["ipfilter-net0"] != set || !reflect.DeepEqual(set.entries, want) || vm.config["net1"] != "" {
		t.Errorf("the attach replaced the filter or went on: %+v, %v", got, vm.sets["ipfilter-net0"])
	}
	set.entries = pin
	x.px.mu.Unlock()
	if got := x.running(app).Roles[0]; got.UUID != r.UUID || got.PublicIP == "" {
		t.Fatalf("the attach did not go on after the entry was removed: %+v", got)
	}
}

func TestVPNRunArchivedTargets(t *testing.T) {
	x, app, _ := newVPNRun(t)
	uuid := x.running(app).Roles[0].UUID
	b := x.vpnTestNetwork("p1", "svc", "net2", "zone", "zone", vpnTestSubnet("10.1.2.0/24"))
	c := x.vpnTestNetwork("p1", "svc", "net3", "zone", "zone", vpnTestSubnet("10.1.3.0/24"))
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"networks": []string{b.ID, c.ID}}}, 202)
	x.running(app)
	remove := func(row *cloud.CloudResource, surviving []string) {
		t.Helper()
		x.must(x.h.cloud.DeleteAndArchive(x.ctx, row, time.Now()))
		// An older writer recycled the address range under a different row.
		x.vpnTestNetwork("p1", "svc", "new"+row.ExternalID, "zone", "zone", vpnTestSubnet(networkCIDRs(row)[0]))
		x.h2.vpnQueueDrift(x.ctx)
		a := x.running(app)
		if !slices.Equal(a.VPN.AppliedCIDRs, surviving) || !slices.Equal(x.vpnGrants(uuid), surviving) || len(a.Todo) == 0 || !strings.Contains(x.detail(app), `"id":"vpn-networks"`) {
			t.Fatalf("unexpected surviving networks: %+v", a.VPN)
		}
		routes, err := os.ReadFile(x.guests()[0].Guest.Path("stub/routes"))
		x.must(err)
		if string(routes) != strings.Join(surviving, " ") {
			t.Fatal("guest retained a recycled range")
		}
		x.h.vpnQueueDrift(x.ctx)
		if x.instance(app).Run.JobID != "" {
			t.Fatal("a removed target kept queueing repairs")
		}
	}
	remove(b, networkCIDRs(c))
	remove(c, nil)
}

func TestVPNRunTeardownFencesClaim(t *testing.T) {
	x, app, _ := newVPNRun(t)
	x.phase(app, "apply")
	x.due()
	job, err := x.jobs.ClaimKinds(x.ctx, time.Minute, []string{durablejobs.AppRun})
	x.must(err)
	if job == nil || x.instance(app).Run.VPN == nil {
		t.Fatal("expected a claim with a frozen VPN scope")
	}
	// Organization deletion cannot bypass the project teardown barrier.
	orgs := org.NewRepo(x.db)
	o, err := orgs.Insert(x.ctx, &org.Organization{Name: "VPN test"})
	x.must(err)
	x.set("project", "p1", pgdoc.M{"organizationId": o.ID, "status": StatusDeleteInProgress})
	if _, err := orgs.DeleteOrganization(x.ctx, o.ID); err != org.ErrHasProjects {
		t.Fatalf("organization delete during VPN teardown: %v", err)
	}
	x.must(x.h2.settleApps(x.ctx, "p1"))
	before := x.px.count()
	x.must(x.first.run(x.ctx, job, false))
	x.h.vpnQueueDrift(x.ctx)
	if x.px.count() != before || x.app(app).Status != "DELETING" || x.instance(app).Run.JobID != "" {
		t.Fatal("a stale claim or the maintenance pass escaped teardown")
	}
}

func TestVPNRunLostServer(t *testing.T) {
	x, app, _ := newVPNRun(t)
	id, err := strconv.Atoi(x.running(app).Roles[0].ServerID)
	x.must(err)
	x.fake.set(func(f *buildFake) { delete(f.vms, id) })
	x.change(app, "RETRY", nil, 409)
	if a := x.app(app); a.Status != "FAILED" || a.Message != vpnGone || x.instance(app).Run.JobID != "" {
		t.Fatal("missing installed VPN must fail without a replacement")
	}
	x.wantDel(app, 202, "")
}
