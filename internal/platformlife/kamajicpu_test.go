package platformlife

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// The row kamaji-cpu and the plan's line go by what Proxmox recorded of the kamaji machines in the last hour: a machine that
// used more than half of its cores is named with its numbers. Another group's, another installation's, a stopped and a new
// machine do not count, and nothing is blocked.
func TestKamajiCPU(t *testing.T) {
	in := validInstallation(t)
	in.Status.BOM = &BOMRef{Release: "0.16.1", SHA256: previousSHA256["0.16.1"]}
	const short, spare = "pc-platform-kamaji-pve1-a used %s of its 2 cores", "CPU to spare"
	hour := func(minutes int, cpu string) string { // the rows of an hour; Proxmox leaves cpu out where it has none
		return "[" + strings.Repeat(`{"time":1,"maxcpu":2,"cpu":`+cpu+`},`, minutes) + `{"time":2}]`
	}
	for name, c := range map[string]struct{ rows, status, want string }{
		"busy":                {hour(60, "0.72"), CheckWarn, fmt.Sprintf(short, "72%")},
		"half":                {hour(60, "0.5"), CheckOK, spare},
		"time to spare":       {hour(60, "0.2"), CheckOK, fmt.Sprintf(short, "20%")},
		"new":                 {hour(29, "0.9"), "", ""},
		"cannot be read":      {"!", CheckWarn, "CPU history of VM 101 on pve1 (Proxmox returned HTTP 403 Forbidden)"},
		"no figure at all":    {"[]", "", ""},
		"figures of 30 lines": {hour(30, "0.51"), CheckWarn, fmt.Sprintf(short, "51%")},
	} {
		t.Run(name, func(t *testing.T) {
			vm := func(id int, name, status, tag string) string {
				return fmt.Sprintf(`{"type":"qemu","vmid":%d,"node":"pve1","name":"%s","status":"%s","maxcpu":2,"tags":"proxcloud;%s"}`, id, name, status, tag)
			}
			own, busy := "pc-platform-"+in.ID, hour(60, "0.99")
			f := &preflightPVE{extra: map[string]string{
				"/cluster/resources": "[" + strings.Join([]string{vm(101, "pc-platform-kamaji-pve1-a", "running", own), vm(102, "pc-platform-kamaji-pve1-b", "stopped", own),
					vm(103, "pc-platform-system-pve1-a", "running", own), vm(104, "pc-platform-kamaji-pve1-c", "running", "pc-platform-pi-other")}, ",") + "]",
				"/nodes/pve1/qemu/101/rrddata": c.rows, "/nodes/pve1/qemu/102/rrddata": busy, "/nodes/pve1/qemu/103/rrddata": busy, "/nodes/pve1/qemu/104/rrddata": busy,
			}}
			srv := httptest.NewServer(http.HandlerFunc(f.serve))
			defer srv.Close()
			capi := f.client(t, srv.URL, pve.CAPITokenID)

			row := checkMap(cpuChecks(t.Context(), capi, in))["kamaji-cpu"]
			if row.Status != c.status || !strings.Contains(row.Message, c.want) || strings.Contains(row.Message, "%!") ||
				strings.Contains(row.Message, "99%") {
				t.Errorf("row %+v", row)
			}
			plan := must(PlanFor(in, ""))
			blocking := len(plan.Upgrade.Blocking)
			plan.NeedKamajiCPU(t.Context(), in, capi)
			warns := c.status == CheckWarn && c.rows != "!"
			if e := effect(t, plan.Upgrade, "Kubernetes clusters"); e.Interrupts != warns || strings.Contains(e.What, "more machines") != warns {
				t.Errorf("effect %+v", e)
			}
			// The move that replaces the members of etcd alone too, and not one that only the record notes.
			for class, says := range map[string]bool{ClassChart: warns, ClassRecordOnly: false} {
				rows := []PlanChange{{Cluster: ClusterName, Name: etcdCPU, Class: class}}
				p := Plan{Upgrade: &Upgrade{Changes: rows, Effects: in.effects(rows)}}
				if p.NeedKamajiCPU(t.Context(), in, capi); p.Upgrade.Effects[0].Interrupts != says {
					t.Errorf("class %s: %+v", class, p.Upgrade.Effects[0])
				}
			}
			// Only a change to the Kamaji controller itself puts an extra pod on a kamaji machine.
			for _, move := range []PlanChange{{Name: evictRow, To: "cnpg, proxmox-csi"}, {Name: storeTmpRow}, {Name: storeCountRow}, {Name: evictRow, To: "argocd, kamaji"}} {
				move.Cluster, move.Class = ClusterName, ClassChart
				rows := []PlanChange{move}
				p := Plan{Upgrade: &Upgrade{Changes: rows, Effects: in.effects(rows)}}
				if p.NeedKamajiCPU(t.Context(), in, capi); p.Upgrade.Effects[0].Interrupts != (warns && move.To == "argocd, kamaji") {
					t.Errorf("%+v alone: %+v", move, p.Upgrade.Effects[0])
				}
			}
			if len(plan.Upgrade.Blocking) != blocking {
				t.Errorf("blocked: %q", plan.Upgrade.Blocking)
			}
		})
	}
}

func TestCPUChecksReportInventoryFailureWithoutUpstreamDetails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"errors":{"token":"upstream-secret"}}`)
	}))
	defer srv.Close()
	capi := (&preflightPVE{}).client(t, srv.URL, pve.CAPITokenID)
	rows := checkMap(cpuChecks(t.Context(), capi, validInstallation(t)))
	for _, id := range []string{"kamaji-cpu", "control-plane-cpu"} {
		row := rows[id]
		if row.Status != CheckWarn || !strings.Contains(row.Message, "VM list (Proxmox returned HTTP 401 Unauthorized)") || strings.Contains(row.Message, "upstream-secret") {
			t.Errorf("%s: %+v", id, row)
		}
	}
}

// Where tenant control planes request CPU by default, the members of their etcd do too, and only there: an apply of a release
// before it restarts no member. The plan of the move names it, and with one member that every API stops.
func TestEtcdRequestsCPUWithTheControlPlanes(t *testing.T) {
	old, next := copyBOM(plain(t)), copyBOM(plain(t))
	old.TenantCharts.Kubernetes.Version, next.TenantCharts.Kubernetes.Version = "0.2.1", "0.2.2"
	for members, memory := range map[int]any{1: nil, 3: "256Mi"} {
		for b, cpu := range map[*BOM]any{old: nil, next: "50m"} {
			in := renderInput()
			in.Etcd = RenderEtcd{Members: members, Endpoints: true}
			p, err := componentPart(b, *comp(t, b, ClusterWorkload, kamajiEtcd), in)
			if err != nil {
				t.Fatal(err)
			}
			if r := dig(p.values, "resources", "requests"); dig(r, "cpu") != cpu || dig(r, "memory") != memory {
				t.Errorf("chart %s, %d members: requests %v", b.TenantCharts.Kubernetes.Version, members, r)
			}
		}
		in := validInstallation(t)
		in.Spec.Clusters[0].EtcdMembers = members
		rows := Classify(old, next)
		if e := in.effects(rows)[0]; e.Interrupts != (members == 1) || strings.Contains(e.What, "10 to 16 seconds") != (members == 1) {
			t.Errorf("%d members: %+v", members, e)
		}
		if len(rows) != 2 || rows[1].Name != "etcd.cpu" || rows[1].Class != ClassChart || !strings.Contains(rows[1].Impact, "one at a time") {
			t.Errorf("rows %+v", rows)
		}
	}
	// A release whose move replaces etcd for its chart has that row alone.
	if from, _ := Lookup(previousSHA256["0.16.1"]); len(from.Release) > 0 {
		for _, c := range Classify(from.BOM, next) {
			if c.Name == "etcd.cpu" {
				t.Errorf("a second row for etcd: %+v", c)
			}
		}
	}
}

// cpuMove is a platform of release 0.17.1 with so many etcd members and a tenant cluster of so many control planes, on this
// build's BOM as the one of a release: the start of its upgrade.
func cpuMove(t *testing.T, members, planes int) (*platform, *etcdWorld) {
	t.Helper()
	kept, ok := Lookup(previousSHA256["0.17.1"])
	if !ok {
		t.Fatal("this build does not embed the 0.17.1 BOM")
	}
	next := withCurrentBOM(t, func(b *BOM) { b.Release = "0.18.0" })
	p := newPlatform(t, RunApply)
	provider := func(image string) { // as it runs once it has restarted
		p.seed.put(capmoxPath, capmoxDeployment(image))
		p.wl.put(capmoxPath, capmoxDeployment(image))
	}
	provider(kept.BOM.Images.CAPMOX)
	old := refOf(kept)
	p.mutate(func(run *Run, in *Installation, _ *Secrets) {
		run.BOM, in.Status.BOM, in.Spec.Clusters[0].EtcdMembers = old, &old, members
		in.group(groupKamaji).MemoryMiB, in.group(groupKamaji).Cores = 32768, 8
	})
	p.only(stageWorkloadPlatform)
	if end := p.until(30); end != "complete" || len(p.etcd.members) != members {
		t.Fatalf("the platform on 0.17.1: %s, %d members: %+v", end, len(p.etcd.members), p.stage(stageWorkloadPlatform))
	}
	p.etcd.tenant("pc-a", "a-kamaji-cp", planes, planes)
	provider(next.Images.CAPMOX)
	p.start(t, next.SHA256, "upgrade lab to 0.18.0")
	p.upTo(stageWorkloadPlatform)
	p.etcd.parts, p.etcd.asked, p.etcd.broken = nil, nil, nil
	return p, p.etcd
}

// The move that only gives three members their CPU request replaces them one at a time, and no client feels it, however long
// ArgoCD takes to sync the new template: until then every pod runs the one the StatefulSet has. The next apply has nothing to do
// and asks etcd nothing.
func TestEtcdCPUMoveReplacesMembersOneByOne(t *testing.T) {
	for lag := range 7 {
		p, w := cpuMove(t, 3, 3)
		p.seed.lag = lag
		w.lead = 2 // the first to go
		servers := w.apiPods("pc-a", "a-kamaji-cp")
		if end := p.until(40); end != "complete" || !slices.Equal(w.apiPods("pc-a", "a-kamaji-cp"), servers) || len(w.broken) != 0 || !slices.Equal(w.parts, []int{3, 2, 1, 0, 3}) {
			t.Fatalf("a sync after %d reads: %s, felt %v, partitions %v: %+v", lag, end, w.broken, w.parts, p.stage(stageWorkloadPlatform))
		}
		p.requestCPU(t)
		p.apply(t)
		if end := p.until(40); end != "complete" || len(w.asked) != 0 || len(w.broken) != 0 {
			t.Errorf("an apply after it: %s, asked %v, felt %v", end, w.asked, w.broken)
		}
	}
}

// requestCPU fails unless every member of etcd runs with its CPU request.
func (p *platform) requestCPU(t *testing.T) {
	t.Helper()
	for i := range 3 {
		if got := jsonOf(p.wl.obj(etcdPods + etcdPod(i))["spec"]); !strings.Contains(got, `"cpu":"50m"`) {
			t.Errorf("%s runs %s", etcdPod(i), got)
		}
	}
}

// The new template is written and does not come by itself: its sync ended Failed, or somebody took syncPolicy.automated away.
// The run starts it, and the members are replaced after it.
func TestEtcdCPUMoveBringsTheSyncItWaitsFor(t *testing.T) {
	const app = "pc-platform-kamaji-etcd"
	for name, edit := range map[string]func(p *platform, app map[string]any){
		"failed": func(p *platform, o map[string]any) {
			source := dig(o, "spec", "source")
			o["status"] = map[string]any{"health": map[string]any{"status": "Healthy"}, "sync": map[string]any{"status": "OutOfSync", "comparedTo": map[string]any{"source": source}},
				"operationState": map[string]any{"phase": "Failed", "message": "one or more objects failed to apply", "syncResult": map[string]any{"source": source}}}
			p.seed.onSync = func(name string) {
				if name == app {
					p.seed.argoSyncs(o)
				}
			}
		},
		"no automated sync": func(p *platform, o map[string]any) {
			delete(dig(o, "spec", "syncPolicy").(map[string]any), "automated")
			delete(p.seed.unsynced, app)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, w := cpuMove(t, 3, 1)
			p.seed.unsynced[app] = true
			p.until(1) // it writes the source, and waits
			edit(p, p.seed.obj(etcdApp))
			if end := p.until(40); end != "complete" || len(w.broken) != 0 || !slices.Equal(w.parts, []int{3, 2, 1, 0, 3}) {
				t.Fatalf("%s, felt %v, partitions %v, syncs %v: %+v", end, w.broken, w.parts, p.seed.syncs, p.stage(stageWorkloadPlatform))
			}
			p.requestCPU(t)
		})
	}
}

// A site whose upgrade ended before its members were replaced (builds between 0.17.1 and 0.18.0): the StatefulSet has the new
// template, and every pod runs the one before. The next apply replaces them. The plan before it has no row for that, because
// the record and the settings agree, and still refuses the apply while a member would find no room.
func TestEtcdMembersThatWereLeftBehindAreReplaced(t *testing.T) {
	p, w := cpuMove(t, 3, 3)
	p.seed.unsynced["pc-platform-kamaji-etcd"] = true
	p.until(1) // it writes the source, and ends there
	p.seed.mu.Lock()
	delete(p.seed.unsynced, "pc-platform-kamaji-etcd")
	p.seed.argoSyncs(p.seed.objs[etcdApp])
	p.seed.mu.Unlock()
	p.apply(t)
	if template := jsonOf(p.wl.obj(etcdSts)); !strings.Contains(template, `"cpu":"50m"`) || strings.Contains(jsonOf(p.wl.obj(etcdPods + etcdPod(0))["spec"]), `"cpu":"50m"`) {
		t.Fatalf("not the site after the fault: %s", template)
	}

	_, in, sec := p.state.snapshot()
	_, wl := RollClients(t.Context(), in, sec)
	planned := func() Plan {
		plan := must(PlanFor(in, ""))
		plan.NeedEtcd(in, func(b *BOM) EtcdRead { return ReadEtcd(t.Context(), in, b, RollSite{Workload: wl}) })
		return plan
	}
	if plan := planned(); len(plan.Changes) != 0 || len(plan.Blocking) != 0 {
		t.Errorf("the plan: %+v, refused %v", plan.Changes, plan.Blocking)
	}
	p.full("pc-platform-kamaji-pve2", 49)
	if plan := planned(); len(plan.Blocking) != 1 || !strings.Contains(plan.Blocking[0], "kamaji-etcd-2 requests 50m of CPU") {
		t.Errorf("without room: %v", plan.Blocking)
	}
	p.full("pc-platform-kamaji-pve2", 150)

	if end := p.until(40); end != "complete" || len(w.broken) != 0 || !slices.Equal(w.parts, []int{3, 2, 1, 0, 3}) {
		t.Fatalf("%s, felt %v, partitions %v: %+v", end, w.broken, w.parts, p.stage(stageWorkloadPlatform))
	}
	p.requestCPU(t)
}

// A single member restarts for it, once, and with it the one API server of a cluster stands without its etcd: what the plan
// says of such a site. No API server is replaced there either.
func TestEtcdCPUMoveRestartsASingleMember(t *testing.T) {
	p, w := cpuMove(t, 1, 1)
	servers := w.apiPods("pc-a", "a-kamaji-cp")
	if end := p.until(40); end != "complete" || !slices.Equal(w.apiPods("pc-a", "a-kamaji-cp"), servers) || len(w.members) != 1 {
		t.Fatalf("%s, %d members: %+v", end, len(w.members), p.stage(stageWorkloadPlatform))
	}
	if got := jsonOf(p.wl.obj(etcdPods + etcdPod(0))["spec"]); !strings.Contains(got, `"cpu":"50m"`) {
		t.Errorf("the member runs %s", got)
	}
	if len(w.broken) != 2 || !strings.Contains(w.broken[0], "etcd without a majority") || !strings.Contains(w.broken[1], "loses its only etcd member") {
		t.Errorf("felt %v, want one restart", w.broken)
	}
}

// That move restarts a single member too: with a tenant cluster of several control planes the plan and stage 1 refuse it, and
// not stage 9 in the middle of the upgrade. An apply of the installed release restarts nothing and is only warned.
func TestEtcdCPUMoveIsRefusedWithOneMemberUnderAnHACluster(t *testing.T) {
	const want = "etcdMembers is 1, and 1 tenant clusters have several control planes"
	p, w := cpuMove(t, 1, 3)
	p.only(StageValidate)
	p.mutate(func(run *Run, in *Installation, _ *Secrets) {
		run.Stages[0].State, run.Began, run.FromPhase, in.Status.Phase = StagePending, true, PhaseReady, PhaseApplying
	})
	if end, s := p.once(), p.stage(StageValidate); end != "fail:"+CodePreflightFailed || !strings.Contains(s.Message, want) || len(w.broken) != 0 {
		t.Errorf("stage 1: %s, felt %v: %+v", end, w.broken, s)
	}
	_, in, sec := p.state.snapshot()
	seed, wl := RollClients(t.Context(), in, sec)
	read := func(b *BOM) EtcdRead { return ReadEtcd(t.Context(), in, b, RollSite{Seed: seed, Workload: wl}) }
	in.Status.TargetBOM = nil
	plan := must(PlanFor(in, ""))
	plan.NeedEtcd(in, read)
	if u := plan.Upgrade; u.Allowed || u.Confirm != "" || !strings.Contains(strings.Join(u.Blocking, " "), want) || len(plan.Blocking) != 0 {
		t.Errorf("the plan allows the upgrade (%v, %q), or refuses an apply of 0.17.1 with %q", u.Allowed, u.Blocking, plan.Blocking)
	}
	kept, _ := Lookup(previousSHA256["0.17.1"])
	if r := read(kept.BOM); r.err != nil || len(r.Blocking) != 0 || len(r.Warnings) != 1 {
		t.Errorf("an apply of 0.17.1: %+v", r)
	}
}

// full puts a pod on the machine of the kamaji group that leaves so many thousandths of its two cores to others.
func (p *platform) full(node string, left int) {
	pod := meta("filler", nil)
	pod["spec"] = map[string]any{"nodeName": node, "containers": []any{map[string]any{"resources": map[string]any{"requests": map[string]any{"cpu": fmt.Sprintf("%dm", 2000-left)}}}}}
	pod["status"] = map[string]any{"phase": "Running"}
	p.wl.put(seedNS+"pc-a/pods/filler-"+node, pod)
}

// A member that is replaced for the CPU request and finds no machine with so much left stays Pending, and with one member every
// API is away for as long. The plan and stage 1 refuse the upgrade before anything moves; what the machines use says nothing of it.
func TestEtcdCPUMoveNeedsRoom(t *testing.T) {
	const node = "pc-platform-kamaji-pve2"
	pinned := func(p *platform, members int) { // the volumes are on Proxmox node pve2, as those of a local store
		p.wl.put("/api/v1/persistentvolumes/local", map[string]any{"spec": map[string]any{"nodeAffinity": map[string]any{"required": map[string]any{"nodeSelectorTerms": []any{map[string]any{
			"matchExpressions": []any{map[string]any{"key": "topology.kubernetes.io/zone", "operator": "In", "values": []any{"pve2"}}}}}}}}})
		p.wl.obj("/api/v1/nodes/" + node)["metadata"].(map[string]any)["labels"].(map[string]any)["topology.kubernetes.io/zone"] = "pve2"
		for i := range members {
			p.wl.obj(etcdClaims + etcdPod(i))["spec"] = map[string]any{"volumeName": "local"}
		}
	}
	another := func(p *platform, zone string) map[string]any { // a second machine, with all of its cores left
		p.grow(2, true)
		n := p.wl.obj("/api/v1/nodes/" + node + "-2")
		n["metadata"].(map[string]any)["labels"].(map[string]any)["topology.kubernetes.io/zone"] = zone
		return n
	}
	grows := func(p *platform) { // the settings ask for three members, and one runs
		p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Clusters[0].EtcdMembers = 3 })
	}
	for name, c := range map[string]struct {
		members int
		edit    func(*platform)
		want    string // "" = the upgrade may start
	}{
		"one member, 49m left": {1, func(p *platform) { p.full(node, 49); pinned(p, 1) },
			"kamaji-etcd-0 requests 50m of CPU from this release on, and of the machines that can hold its volume pc-platform-kamaji-pve2 has 49m and 8192 MiB left that no pod requests. " +
				"It would not start again. Add a machine to the group on the Proxmox node pve2"},
		"one member, 50m left":                  {1, func(p *platform) { p.full(node, 50); pinned(p, 1) }, ""},
		"three on one machine, 149m left":       {3, func(p *platform) { p.full(node, 149) }, "kamaji-etcd-0 requests 50m of CPU and 256 MiB of memory from this release on"},
		"three on one machine, 150m left":       {3, func(p *platform) { p.full(node, 150) }, ""},
		"a machine that cannot hold the volume": {1, func(p *platform) { p.full(node, 49); pinned(p, 1); another(p, "pve1") }, "pc-platform-kamaji-pve2 has 49m"},
		"a second machine beside the volume":    {1, func(p *platform) { p.full(node, 49); pinned(p, 1); another(p, "pve2") }, ""},
		"a second machine that takes no pods": {1, func(p *platform) {
			p.full(node, 49)
			another(p, "pve2")["spec"] = map[string]any{"unschedulable": true}
		}, "has 49m"},
		"a second machine that the autoscaler ends": {1, func(p *platform) {
			p.full(node, 49)
			another(p, "pve2")["spec"] = map[string]any{"taints": []any{map[string]any{"key": removalTaint, "effect": "NoSchedule"}}}
		}, "has 49m"},
		"a second machine without memory": {3, func(p *platform) {
			p.full(node, 100)
			another(p, "pve2")["status"].(map[string]any)["allocatable"] = map[string]any{"cpu": "2", "memory": "200Mi"}
		}, "kamaji-etcd-0 requests"},
		"a pod that ended holds nothing": {1, func(p *platform) {
			p.full(node, 49)
			p.wl.obj(seedNS + "pc-a/pods/filler-" + node)["status"] = map[string]any{"phase": "Succeeded"}
		}, ""},
		"machines, saved and not applied": {1, func(p *platform) {
			p.full(node, 49)
			p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.group(groupKamaji).Count = 2 })
		}, ""},
		"a member that is down already": {1, func(p *platform) {
			p.full(node, 49)
			delete(p.wl.obj(etcdPods + etcdPod(0))["spec"].(map[string]any), "nodeName")
		}, ""},
		"a site with more pods than one answer holds": {1, func(p *platform) {
			for i := range 700 {
				p.wl.put(fmt.Sprintf("%sa-load/pods/p%d", seedNS, i), meta("p", map[string]any{"pad": strings.Repeat("x", 13<<10)}))
			}
			p.full(node, 49) // on the second page
		}, "has 49m"},
		// The two members that join come before the first one is replaced, and hold their room by then.
		"one grows to three, 149m left": {1, func(p *platform) { p.full(node, 149); grows(p) },
			"kamaji-etcd-0 requests 50m of CPU and 256 MiB of memory, and of the machines that can hold its volume pc-platform-kamaji-pve2 has 49m and 7680 MiB left that no pod requests when the members before it run. " +
				"It would not start again. Add a machine to the group (a higher minimum when it autoscales). Or keep one member"},
		"one grows to three, 150m left": {1, func(p *platform) { p.full(node, 150); grows(p) }, ""},
		"one grows to three, 99m left": {1, func(p *platform) { p.full(node, 99); grows(p) },
			"kamaji-etcd-2 requests 50m of CPU and 256 MiB of memory, and of the machines that can hold its volume pc-platform-kamaji-pve2 has 49m"},
		// The new members go to the machine that has none yet, and leave the first one the room beside its volume.
		"one grows to three, a second machine": {1, func(p *platform) { p.full(node, 50); pinned(p, 1); another(p, "pve1"); grows(p) }, ""},
		"one grows to three, a second machine for one alone": {1, func(p *platform) {
			p.full(node, 99)
			pinned(p, 1)
			p.full(str(another(p, "pve1"), "metadata", "name"), 50)
			grows(p)
		}, "kamaji-etcd-0 requests"},
	} {
		t.Run(name, func(t *testing.T) {
			p, w := cpuMove(t, c.members, 1)
			c.edit(p)
			p.only(StageValidate)
			p.mutate(func(run *Run, in *Installation, _ *Secrets) {
				run.Stages[0].State, run.Began, run.FromPhase, in.Status.Phase = StagePending, true, PhaseReady, PhaseApplying
			})
			end := p.once()
			_, in, sec := p.state.snapshot()
			in.Status.TargetBOM = nil
			_, wl := RollClients(t.Context(), in, sec)
			plan := must(PlanFor(in, ""))
			plan.NeedEtcd(in, func(b *BOM) EtcdRead { return ReadEtcd(t.Context(), in, b, RollSite{Workload: wl}) })
			u, s := plan.Upgrade, p.stage(StageValidate)
			if len(plan.Blocking) != 0 || len(w.broken) != 0 {
				t.Errorf("an apply of 0.17.1 is refused with %q; felt %v", plan.Blocking, w.broken)
			}
			if c.want == "" {
				if end != "complete" || !u.Allowed {
					t.Errorf("%s: %+v, plan %q", end, s, u.Blocking)
				}
			} else if end != "fail:"+CodePreflightFailed || !strings.Contains(s.Message, c.want) || u.Allowed || u.Confirm != "" || !strings.Contains(strings.Join(u.Blocking, " "), c.want) {
				t.Errorf("%s: %s\nplan %q", end, s.Message, u.Blocking)
			}
		})
	}
}

// Stage 9 looks again right before each member goes: a machine that filled up since stage 1 holds the run there with the
// member serving, and the run goes on by itself once there is room.
func TestEtcdCPUMoveLooksForRoomAgain(t *testing.T) {
	const node = "pc-platform-kamaji-pve2"
	for members, was := range map[int]string{1: "kamaji-etcd-0", 3: "kamaji-etcd-1"} {
		p, w := cpuMove(t, members, 1)
		uid := func() string { return str(p.wl.obj(etcdPods+was), "metadata", "uid") }
		before := uid()
		p.full(node, map[int]int{1: 49, 3: 99}[members]) // of three, the first to go has room
		end, s := p.until(4), p.stage(stageWorkloadPlatform)
		if end != "defer:waiting_workload_platform" || uid() != before || len(w.broken) != 0 || !strings.Contains(s.Message, was+" was not replaced and goes on running: "+was+" requests 50m") {
			t.Fatalf("%d members: %s, felt %v, partitions %v: %+v", members, end, w.broken, w.parts, s)
		}
		p.full(node, 50*members)
		if end := p.until(40); end != "complete" || uid() == before {
			t.Errorf("%d members, with room: %s: %+v", members, end, p.stage(stageWorkloadPlatform))
		}
	}
}

// The growth goes through with exactly the room that stage 1 asks for, and with less a member that runs goes on running.
func TestEtcdGrowsInTheRoomItWasGiven(t *testing.T) {
	const node = "pc-platform-kamaji-pve2"
	p, w := cpuMove(t, 1, 1)
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Clusters[0].EtcdMembers = 3 })
	p.full(node, 150)
	w.grown(t, p.until(40))

	// A single member that requests CPU already asks for memory when it becomes one of three.
	p, _ = cpuMove(t, 1, 1)
	if end := p.until(40); end != "complete" {
		t.Fatalf("one member: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
	_, in, sec := p.state.snapshot()
	in.Spec.Clusters[0].EtcdMembers = 3
	_, wl := RollClients(t.Context(), in, sec)
	cur := must(Current())
	for memory, fits := range map[string]bool{"767Mi": false, "768Mi": true} {
		p.wl.obj("/api/v1/nodes/" + node)["status"].(map[string]any)["allocatable"] = map[string]any{"cpu": "2", "memory": memory}
		r := ReadEtcd(t.Context(), in, cur.BOM, RollSite{Workload: wl})
		if why := strings.Join(r.Blocking, " "); r.err != nil || fits != (why == "") || !fits && !strings.Contains(why, "kamaji-etcd-0 requests 50m of CPU and 256 MiB of memory, and") {
			t.Errorf("%s: %v, %q", memory, r.err, why)
		}
	}
}

// A growth that stopped at two members does not go back to one, so no refusal offers that: not the one for room, and not the
// one for the disk.
func TestEtcdGrowthThatBeganOffersNoWayBack(t *testing.T) {
	p, _ := cpuMove(t, 1, 1)
	p.full("pc-platform-kamaji-pve2", 99)
	p.pve.avail = 0
	_, in, sec := p.state.snapshot()
	in.Spec.Clusters[0].EtcdMembers = 3
	_, wl := RollClients(t.Context(), in, sec)
	es, _ := p.r.Provider(t.Context(), "")
	// One member first: with two, the site makes the second one's volume claim, which is a third reason after that.
	for i, offers := range []int{2, 0} {
		members := i + 1
		p.wl.obj(etcdSts)["spec"].(map[string]any)["replicas"] = members
		r := ReadEtcd(t.Context(), in, must(Current()).BOM, RollSite{CAPI: must(TokenClient(es, sec.CAPI)), Workload: wl})
		if why := strings.Join(r.Blocking, "\n"); r.err != nil || len(r.Blocking) != 2 || strings.Count(why, "Or keep one member") != offers {
			t.Errorf("%d members: %v, %s", members, r.err, why)
		}
	}
}

// The wave's write replaces a single member, and comes after the step's last receipt. A run that stopped between the two looks
// for room again: the machine filled up meanwhile, and the member goes on running until there is room.
func TestEtcdCPUMoveLooksForRoomAfterItsReceipt(t *testing.T) {
	const node = "pc-platform-kamaji-pve2"
	p, w := cpuMove(t, 1, 1)
	uid := func() string { return str(p.wl.obj(etcdPods+etcdPod(0)), "metadata", "uid") }
	before := uid()
	p.mutate(func(run *Run, _ *Installation, _ *Secrets) {
		run.Stages[slices.IndexFunc(run.Stages, func(s Stage) bool { return s.ID == stageWorkloadPlatform })].Receipt = &StageReceipt{EtcdSteps: []string{etcdDone}}
	})
	p.full(node, 49)
	if end, s := p.until(4), p.stage(stageWorkloadPlatform); end != "defer:waiting_workload_platform" || uid() != before || len(w.broken) != 0 || !strings.Contains(s.Message, "kamaji-etcd-0 was not replaced and goes on running: ") {
		t.Fatalf("%s, felt %v: %+v", end, w.broken, s)
	}
	p.full(node, 50)
	if end := p.until(40); end != "complete" || uid() == before || len(w.broken) != 2 {
		t.Errorf("with room: %s, felt %v: %+v", end, w.broken, p.stage(stageWorkloadPlatform))
	}
}
