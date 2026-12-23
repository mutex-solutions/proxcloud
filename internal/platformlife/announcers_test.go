package platformlife

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Which node groups answer for the load balancer addresses, per layout, and that a platform chart before 0.1.5 is
// neither asked nor given the value.
func TestAnnouncers(t *testing.T) {
	g := func(name string, count, most int) RenderNodeGroup {
		return RenderNodeGroup{Name: name, Count: count, Max: most}
	}
	b := plain(t)
	for name, tc := range map[string]struct {
		groups []RenderNodeGroup
		want   []string
	}{
		"two system machines":                     {[]RenderNodeGroup{g("system", 2, 0), g("kamaji", 2, 0), g("dbaas", 2, 0)}, []string{"system"}},
		"one machine per group":                   {[]RenderNodeGroup{g("system", 1, 0), g("kamaji", 1, 0), g("dbaas", 1, 0)}, []string{"system", "dbaas", "kamaji"}},
		"the same in another order":               {[]RenderNodeGroup{g("dbaas", 1, 0), g("kamaji", 1, 0), g("system", 1, 0)}, []string{"system", "dbaas", "kamaji"}},
		"one, and kamaji autoscales":              {[]RenderNodeGroup{g("system", 1, 0), g("kamaji", 1, 3), g("dbaas", 1, 0)}, []string{"system", "dbaas"}},
		"one, and both others autoscale":          {[]RenderNodeGroup{g("system", 1, 0), g("kamaji", 1, 3), g("dbaas", 1, 3)}, []string{"system"}},
		"system autoscales from two":              {[]RenderNodeGroup{g("system", 2, 4), g("kamaji", 1, 0), g("dbaas", 1, 0)}, []string{"system"}},
		"system autoscales from one":              {[]RenderNodeGroup{g("system", 1, 4), g("kamaji", 1, 0), g("dbaas", 1, 0)}, []string{"system", "dbaas", "kamaji"}},
		"sandboxes of a fixed size never answer":  {[]RenderNodeGroup{g("system", 1, 0), g("kamaji", 1, 0), g("dbaas", 1, 0), g(SandboxGroup, 3, 0)}, []string{"system", "dbaas", "kamaji"}},
		"sandboxes that autoscale never answer":   {[]RenderNodeGroup{g("system", 1, 0), g("kamaji", 1, 3), g("dbaas", 1, 3), g(SandboxGroup, 1, 3)}, []string{"system"}},
		"one machine at the minimum of the group": {[]RenderNodeGroup{g("system", 1, 1), g("kamaji", 1, 1), g("dbaas", 1, 0)}, []string{"system", "dbaas"}},
	} {
		if got := announcers(b, tc.groups); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}

	selectors := func(b *BOM) any {
		p, err := componentPart(b, *comp(t, b, ClusterWorkload, platformComponent), renderInput())
		if err != nil {
			t.Fatal(err)
		}
		return dig(p.values, "platform", "metallb", "nodeSelectors")
	}
	want := []any{map[string]any{"matchExpressions": []any{map[string]any{"key": GroupLabel, "operator": "In", "values": []any{"system"}}}}}
	if got := selectors(b); !reflect.DeepEqual(got, want) {
		t.Errorf("chart %s gets %v, want %v", comp(t, b, ClusterWorkload, platformComponent).Chart.Version, got, want)
	}
	comp(t, b, ClusterWorkload, platformComponent).Chart.Version = "0.1.4"
	if got := selectors(b); got != nil || announcers(b, renderInput().Cluster.NodeGroups) != nil {
		t.Errorf("chart 0.1.4 would drop the value without a word, and gets %v", got)
	}
}

// The L2Advertisement names the machines of the value, and without it is the object of chart 0.1.4.
func TestL2AdvertisementNodeSelectors(t *testing.T) {
	helm := helmBin(t)
	render := func(metallb map[string]any) any {
		metallb["addresses"] = []any{"192.0.2.240-192.0.2.250"}
		for _, o := range helmChart(t, helm, "platform", "proxcloud-platform", "proxcloud-system", map[string]any{"platform": map[string]any{"enabled": true, "metallb": metallb}}) {
			if o["kind"] == "L2Advertisement" {
				return o["spec"]
			}
		}
		t.Fatal("no L2Advertisement")
		return nil
	}
	if got, want := render(map[string]any{}), any(map[string]any{"ipAddressPools": []any{"services"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("without the value: %v, want %v", got, want)
	}
	selectors := []any{map[string]any{"matchExpressions": []any{map[string]any{"key": GroupLabel, "operator": "In", "values": []any{"system", "dbaas"}}}}}
	if got, want := render(map[string]any{"nodeSelectors": selectors}), any(map[string]any{"ipAddressPools": []any{"services"}, "nodeSelectors": selectors}); !reflect.DeepEqual(got, want) {
		t.Errorf("with the value: %v, want %v", got, want)
	}
}

// MetalLB gives the address of a Service with externalTrafficPolicy Local only to a machine that answers for addresses
// and runs a pod of it. system always answers, so the pods of every such Service of the platform cluster run there.
func TestLocalServicesRunOnAnAnnouncer(t *testing.T) {
	helm, b := helmBin(t), storeRunFixture(t)
	in := storeRenderInput()
	in.ObjectStore = storeRunInstallation(t).Spec.ObjectStore
	gw := b.Components[slices.IndexFunc(b.Components, func(c Component) bool { return c.Name == servicesGateway })]
	gateway, err := gatewayChartValues(b, gw, in)
	if err != nil {
		t.Fatal(err)
	}
	proxy := sandboxChartValues(sandboxRender(sharedSandbox()))
	proxy["mode"] = SandboxShared
	for chart, values := range map[string]map[string]any{"proxcloud-services-gateway": gateway, "proxcloud-sandbox": proxy} {
		objs, local := helmChart(t, helm, "x", chart, "x", values), 0
		for _, svc := range objs {
			if svc["kind"] != "Service" || str(svc, "spec", "type") != "LoadBalancer" {
				continue
			}
			if str(svc, "spec", "externalTrafficPolicy") != "Local" {
				t.Errorf("%s: Service %s is not Local: this test does not know it", chart, str(svc, "metadata", "name"))
			}
			local++
			i := slices.IndexFunc(objs, func(o map[string]any) bool {
				return o["kind"] == "Deployment" && reflect.DeepEqual(dig(o, "spec", "selector", "matchLabels"), dig(svc, "spec", "selector"))
			})
			if i < 0 || !reflect.DeepEqual(dig(objs[i], "spec", "template", "spec", "nodeSelector"), any(map[string]any{GroupLabel: GroupSystem})) {
				t.Errorf("%s: the pods of Service %s are not held to group system", chart, str(svc, "metadata", "name"))
			}
		}
		if local == 0 {
			t.Errorf("%s: no Service of type LoadBalancer", chart)
		}
	}
}

// The plan's row announcers: on the upgrade that brings the chart, on a later change of the groups, and never without
// one. The record is what the run built.
func TestAnnouncersPlanRow(t *testing.T) {
	row := func(changes []PlanChange) *PlanChange {
		if i := slices.IndexFunc(changes, func(c PlanChange) bool { return c.Name == "announcers" }); i >= 0 {
			return &changes[i]
		}
		return nil
	}
	plan := func(in *Installation) Plan {
		p, err := PlanFor(in, "")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	in := builtPlatform(t)
	if c := row(plan(in).Changes); c != nil {
		t.Errorf("the machines of every group answer as before, and the plan says %+v", c)
	}
	in.group("system").Count = 2
	c := row(plan(in).Changes)
	if c == nil || c.From != "the machines of every group" || c.To != "the machines of system" || c.Stage != stageWorkloadPlatform || c.Blocking != "" ||
		!strings.Contains(c.Impact, "moves once") || strings.Contains(c.Impact, "NO address answers") {
		t.Fatalf("two system machines: %+v", c)
	}
	built := func(groups []string, machines map[string]int) {
		in.Status.Clusters[0].Announcers, in.Status.Clusters[0].AnnouncerMachines = groups, machines
	}
	built([]string{"system"}, map[string]int{"system": 2})
	if c := row(plan(in).Changes); c != nil {
		t.Errorf("as built, and the plan says %+v", c)
	}
	in.group("system").Count = 1 // back to one: the others are needed again
	if c := row(plan(in).Changes); c == nil || c.From != "the machines of system" || c.To != "the machines of system, dbaas, kamaji" || c.Stage != stageCluster ||
		!strings.Contains(c.Impact, "moves once or twice, in stages cluster and workload-platform") || !strings.Contains(c.Impact, "Between the two stages one machine of system answers alone") {
		t.Errorf("back to one system machine: %+v", c)
	}
	in.Status.Sandbox = &SandboxStatus{Placement: SandboxShared} // no speaker runs on its machines
	built(nil, nil)
	if c := row(plan(in).Changes); c != nil {
		t.Errorf("one machine per group and a shared sandbox group, and the plan says %+v", c)
	}
	in.Status.Sandbox = nil
	built([]string{"system", "dbaas", "kamaji"}, map[string]int{"system": 1, "dbaas": 1, "kamaji": 1})
	in.group("kamaji").Autoscale = scale(1, 3)
	if c := row(plan(in).Changes); c == nil || c.To != "the machines of system, dbaas" || c.Stage != stageCluster || !strings.Contains(c.Impact, "moves once,") || strings.Contains(c.Impact, "NO address answers") {
		t.Errorf("kamaji autoscales: %+v", c)
	}
	in.group("dbaas").Autoscale = scale(1, 3)
	if c := row(plan(in).Changes); c == nil || c.To != "the machines of system" || !strings.Contains(c.Impact, "NO address answers. Give system two machines.") {
		t.Errorf("one system machine alone: %+v", c)
	}

	// Both already autoscale and system goes from two machines to one: the same group answers, with one machine. Said once.
	built([]string{"system"}, map[string]int{"system": 2})
	if c := row(plan(in).Changes); c == nil || c.From != "the machines of system: 2" || c.To != "the machines of system: 1" || c.Stage != stageCluster ||
		!strings.Contains(c.Impact, "a removed machine of system answers for moves") || !strings.Contains(c.Impact, "NO address answers") {
		t.Errorf("system down to one machine: %+v", c)
	}
	built([]string{"system"}, map[string]int{"system": 1})
	if c := row(plan(in).Changes); c != nil {
		t.Errorf("one machine alone, as built, and the plan says %+v", c)
	}
	// And up again: the machine that joins answers.
	in.group("system").Count = 2
	if c := row(plan(in).Changes); c == nil || c.From != "the machines of system: 1" || c.To != "the machines of system: 2" || c.Stage != stageCluster ||
		!strings.Contains(c.Impact, "A machine that joins system can disturb every address") || strings.Contains(c.Impact, "NO address answers") {
		t.Errorf("system up to two machines: %+v", c)
	}

	// kamaji stops to autoscale and dbaas starts: stage 7 takes dbaas off, stage 9 adds kamaji, and system is alone between.
	in.group("system").Count, in.group("kamaji").Autoscale = 1, nil
	built([]string{"system", "dbaas"}, map[string]int{"system": 1, "dbaas": 1})
	if c := row(plan(in).Changes); c == nil || c.To != "the machines of system, kamaji" || c.Stage != stageCluster || !strings.Contains(c.Impact, "moves once or twice, in stages cluster and workload-platform") ||
		!strings.Contains(c.Impact, "Between the two stages one machine of system answers alone") || strings.Contains(c.Impact, "Give system two machines") {
		t.Errorf("autoscaling goes from kamaji to dbaas: %+v", c)
	}
	// Only stage 9 changes it, and a group of a fixed size that answers gets another machine.
	in.group("dbaas").Autoscale = nil
	if c := row(plan(in).Changes); c == nil || c.Stage != stageWorkloadPlatform || !strings.Contains(c.Impact, "moves once,") {
		t.Errorf("kamaji stops to autoscale: %+v", c)
	}
	built([]string{"system", "dbaas", "kamaji"}, map[string]int{"system": 1, "dbaas": 1, "kamaji": 1})
	in.group("kamaji").Count = 2
	if c := row(plan(in).Changes); c == nil || c.From != "the machines of kamaji: 1" || c.To != "the machines of kamaji: 2" || !strings.Contains(c.Impact, "A machine that joins kamaji can disturb") {
		t.Errorf("another kamaji machine that answers: %+v", c)
	}

	// The upgrade carries the row, once; the installed BOM's chart cannot name the machines, so an apply on it has none.
	prev, err := Previous()
	if err != nil {
		t.Fatal(err)
	}
	old := prev[slices.IndexFunc(prev, func(e Embedded) bool { return e.Release == "0.16.1" })]
	ref := refOf(old)
	in = builtPlatform(t)
	in.Status.BOM, in.group("system").Count = &ref, 2
	p := plan(in)
	if row(p.Changes) != nil || p.Upgrade == nil || row(p.Upgrade.Changes) == nil {
		t.Errorf("from 0.16.1: apply %+v, upgrade %+v", row(p.Changes), p.Upgrade)
	}
	target := p.Upgrade.To
	in.Status.TargetBOM = &target
	if p = plan(in); row(p.Changes) != nil || row(p.Upgrade.Changes) == nil {
		t.Errorf("under way: apply %+v, upgrade %+v", row(p.Changes), row(p.Upgrade.Changes))
	}
}

// The record follows the wave of the platform chart, and says nothing under a chart that cannot name the machines.
func TestRunRecordsTheAnnouncers(t *testing.T) {
	p := newPlatform(t, RunApply)
	p.upTo(stageSeedPlatform)
	if end := p.until(30); end != "complete" {
		t.Fatalf("end %s", end)
	}
	if _, in, _ := p.state.snapshot(); !slices.Equal(in.Status.Clusters[0].Announcers, []string{"system", "dbaas", "kamaji"}) ||
		!reflect.DeepEqual(in.Status.Clusters[0].AnnouncerMachines, map[string]int{"system": 1, "dbaas": 1, "kamaji": 1}) {
		t.Errorf("recorded %+v", in.Status.Clusters[0])
	}
	p, _, _ = upgrading(t) // to a BOM with platform chart 0.1.3
	if end := p.until(30); end != "complete" {
		t.Fatalf("end %s", end)
	}
	if _, in, _ := p.state.snapshot(); in.Status.Clusters[0].Announcers != nil || in.Status.Clusters[0].AnnouncerMachines != nil {
		t.Errorf("chart 0.1.3 recorded as %v", in.Status.Clusters[0].Announcers)
	}
}

// builtRun is a platform a run has built with one machine per group, and a new apply of it with other settings.
func builtRun(t *testing.T, set func(in *Installation)) *platform {
	t.Helper()
	p := newPlatform(t, RunApply)
	p.upTo(stageSeedPlatform)
	if end := p.until(30); end != "complete" {
		t.Fatalf("end %s", end)
	}
	for group, node := range map[string]string{GroupSystem: "pve1", groupKamaji: "pve2", GroupDBaaS: "pve3"} {
		p.size(p.seed, ClusterName, group, node, 1, 1)
	}
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) { set(in) })
	for _, id := range []string{stageCluster, stageWorkloadPlatform} {
		p.again(id)
	}
	return p
}

func (p *platform) recorded() []string {
	_, in, _ := p.state.snapshot()
	return in.Status.Clusters[0].Announcers
}

// A group that answers for the addresses and is to autoscale stops answering before its first new machine can join:
// the cluster's Application carries the new size only once ArgoCD has synced the exclusion.
func TestRunExcludesAGroupBeforeItGrows(t *testing.T) {
	const app = appsPath + "pc-platform-platform"
	p := builtRun(t, func(in *Installation) { in.group(groupKamaji).Autoscale = scale(2, 3) })
	grows := func() bool {
		groups, _ := dig(p.seed.obj(appsPath+ClusterName), "spec", "source", "helm", "valuesObject", "nodeGroups").([]any)
		return slices.ContainsFunc(groups, func(g any) bool { return dig(g, "name") == groupKamaji && dig(g, "autoscale") == true })
	}
	all, less := []string{"system", "dbaas", "kamaji"}, []string{"system", "dbaas"}
	p.seed.unsynced["pc-platform-platform"] = true
	for range 2 { // the second look patches nothing and still waits
		if end := p.once(); end != "defer:waiting_cluster" || !strings.Contains(p.stage(stageCluster).Message, "Waiting for ArgoCD to sync pc-platform-platform") {
			t.Fatalf("end %s: %+v", end, p.stage(stageCluster))
		}
		if got := namedAnnouncers(p.seed.obj(app)); grows() || !slices.Equal(got, less) || !slices.Equal(p.recorded(), all) {
			t.Fatalf("before the sync: the group grows %t, the Application names %v, the record %v", grows(), got, p.recorded())
		}
	}
	delete(p.seed.unsynced, "pc-platform-platform")
	p.seed.mu.Lock()
	source := dig(p.seed.objs[app], "spec", "source")
	p.seed.objs[app]["status"] = map[string]any{"health": map[string]any{"status": "Healthy"}, "sync": map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": source}},
		"operationState": map[string]any{"phase": "Succeeded", "syncResult": map[string]any{"source": source}}}
	p.seed.mu.Unlock()
	if end := p.once(); end != "defer:waiting_cluster" || !grows() || !slices.Equal(p.recorded(), less) || !strings.Contains(p.stage(stageCluster).Message, "machines are Running") {
		t.Fatalf("after the sync: end %s, the group grows %t, the record %v: %+v", end, grows(), p.recorded(), p.stage(stageCluster))
	}
	if n := len(slices.DeleteFunc(slices.Clone(p.seed.patched), func(s string) bool { return !strings.HasPrefix(s, "pc-platform-platform ") })); n != 1 {
		t.Errorf("%d patches of the platform Application: %v", n, p.seed.patched)
	}
}

// The sync that stage 7 waits for needs the token of the seed's ArgoCD, which stage 8 renews: an expired one is renewed
// before the wait, also on a Retry of a run that had already taken the group off.
func TestRunRenewsTheRegistrationBeforeTheExclusion(t *testing.T) {
	p := builtRun(t, func(in *Installation) { in.group(groupKamaji).Autoscale = scale(2, 3) })
	p.seed.unsynced["pc-platform-platform"] = true
	for i := range 2 {
		tokens := len(p.wl.tokens)
		p.seed.objs[managerSecret]["metadata"].(map[string]any)["annotations"].(map[string]any)[tokenExpiryAnnotation] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		if end := p.once(); end != "defer:waiting_cluster" || !strings.Contains(p.stage(stageCluster).Message, "Waiting for ArgoCD to sync pc-platform-platform") {
			t.Fatalf("look %d: end %s: %+v", i, end, p.stage(stageCluster))
		}
		expires, _ := time.Parse(time.RFC3339, str(p.seed.obj(managerSecret), "metadata", "annotations", tokenExpiryAnnotation))
		if len(p.wl.tokens) != tokens+1 || time.Until(expires) < managerTokenRenew {
			t.Fatalf("look %d waits for a sync with a token that expired: %d new tokens, expires %s", i, len(p.wl.tokens)-tokens, expires)
		}
	}
}

// What answers is recorded until the wave of the platform chart has synced another choice: a run that ends between
// stage 7 and that wave leaves the record, and the plan still says that addresses move.
func TestRunKeepsTheAnnouncersUntilTheyMove(t *testing.T) {
	p := builtRun(t, func(in *Installation) {
		// kamaji did autoscale, and does not any more
		in.Status.Clusters[0].Announcers, in.Status.Clusters[0].AnnouncerMachines = []string{"system", "dbaas"}, map[string]int{"system": 1, "dbaas": 1}
	})
	p.seed.unsynced["pc-platform-cert-manager"] = true // stage 9, wave 1
	p.seed.objs[appsPath+"pc-platform-cert-manager"]["status"] = map[string]any{"sync": map[string]any{"status": "OutOfSync"}}
	if end := p.until(10); end != "defer:waiting_workload_platform" || !slices.Equal(p.recorded(), []string{"system", "dbaas"}) {
		t.Fatalf("end %s, the record %v: %+v", end, p.recorded(), p.stage(stageCluster))
	}
	_, in, _ := p.state.snapshot()
	b, err := bomOf(in)
	if err != nil {
		t.Fatal(err)
	}
	if c := in.announcersChange(b); len(c) != 1 || c[0].From != "the machines of system, dbaas" || c[0].To != "the machines of system, dbaas, kamaji" {
		t.Errorf("the plan of the retry: %+v", c)
	}
}

// A system machine that alone answers for the addresses and is deleted before the new one exists takes them all away.
func TestRollSaysWhenNoAddressAnswers(t *testing.T) {
	in, cur := builtPlatform(t), embedded(t)
	says := func() bool {
		rows := rollRows(in, cur, cur, RollRead{DeleteFirst: []string{"system/pve1"}})
		return slices.ContainsFunc(rows, func(c PlanChange) bool {
			return strings.HasPrefix(c.Name, "roll/system@") && strings.Contains(c.Impact, "NO tenant API server, database or other address answers meanwhile")
		})
	}
	if says() {
		t.Error("every machine answers, and the row says that none does")
	}
	in.Status.Clusters[0].Announcers = []string{"system"}
	if !says() {
		t.Error("the row does not say that no address answers")
	}
}
