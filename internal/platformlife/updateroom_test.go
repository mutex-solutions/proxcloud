package platformlife

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

// needsRoom: the Deployment starts a new pod before it may take an old one away.
func needsRoom(d map[string]any) bool {
	replicas := 1.0
	if n, ok := dig(d, "spec", "replicas").(int); ok {
		replicas = float64(n)
	}
	// Kubernetes rounds a share of the replicas up for maxSurge and down for maxUnavailable; 25% is the default of both.
	amount := func(key string, round func(float64) float64) float64 {
		share := "25%"
		switch x := dig(d, "spec", "strategy", "rollingUpdate", key).(type) {
		case int:
			return float64(x)
		case string:
			share = x
		}
		n, err := strconv.ParseFloat(strings.TrimSuffix(share, "%"), 64)
		if err != nil {
			panic(err)
		}
		return round(replicas * n / 100)
	}
	return replicas > 0 && str(d, "spec", "strategy", "type") != "Recreate" && amount("maxSurge", math.Ceil) > 0 && amount("maxUnavailable", math.Floor) == 0
}

// The pods for which an upgrade and a Vault keep room are those that the charts of this release start beside a running one.
func TestSurgePodsAreTheCharts(t *testing.T) {
	var cpu, miB int64
	for _, p := range surgePods {
		cpu, miB = max(cpu, p.milliCPU), max(miB, p.miB)
	}
	if cpu != updateMilliCPU || miB != updateMiB {
		t.Errorf("the largest of them request %dm and %d MiB", cpu, miB)
	}
	helm := helmBin(t)
	in := vaultInput(t)
	in.Vault.Native = vaultNativeSpecFixture()
	seen := []string{"images.capmox"} // no chart: clusterctl installs it
	for _, x := range []struct {
		b  *BOM
		in RenderInput
	}{
		{vaultBOM(t).forFeatures(FeatureObjectStore, FeatureVault), in},
		{embedded(t).forFeatures(FeatureSandbox), sandboxRender(sharedSandbox())},
	} {
		apps, err := Applications(x.b, x.in)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range x.b.Components {
			if c.Cluster != ClusterWorkload || slices.Contains(seen, c.Name) {
				continue
			}
			seen = append(seen, c.Name)
			i := slices.IndexFunc(apps, func(a map[string]any) bool { return str(a, "metadata", "name") == applicationName(c) })
			t.Run(c.Name, func(t *testing.T) {
				t.Parallel()
				chart := pinnedChart
				if strings.HasPrefix(c.Chart.Repo, "https://") {
					chart = upstreamChart
				}
				var want, got surgePod
				for _, p := range surgePods {
					if p.row == c.Name {
						want = surgePod{milliCPU: p.milliCPU, miB: p.miB}
					}
				}
				for key, d := range byKindName(t, helm, chart(t, c.Chart), c.Name, c.Namespace, dig(apps[i], "spec", "source", "helm", "valuesObject")) {
					group, _ := dig(podSpec(d), "nodeSelector", GroupLabel).(string)
					if !strings.HasPrefix(key, "Deployment/") || group != "" && group != GroupSystem || !needsRoom(d) {
						continue
					}
					cpu, memory := sandbox.PodRequests(map[string]any{"spec": podSpec(d)})
					got.milliCPU, got.miB = max(got.milliCPU, cpu), max(got.miB, memory>>20)
				}
				if got.milliCPU != want.milliCPU || got.miB != want.miB {
					t.Errorf("the chart starts pods of %dm and %d MiB beside running ones, surgePods has %dm and %d MiB", got.milliCPU, got.miB, want.milliCPU, want.miB)
				}
			})
		}
	}
	for _, p := range surgePods {
		if !slices.Contains(seen, p.row) {
			t.Errorf("no component %s", p.row)
		}
	}
}

func busyPod(node, cpu, memory string) map[string]any {
	pod := meta("busy", nil)
	pod["spec"] = map[string]any{"nodeName": node, "containers": []any{map[string]any{"resources": map[string]any{"requests": map[string]any{"cpu": cpu, "memory": memory}}}}}
	pod["status"] = map[string]any{"phase": "Running"}
	return pod
}

func TestUpdateRoomProblem(t *testing.T) {
	node := func(name string) map[string]any {
		n := meta(name, map[string]any{GroupLabel: GroupSystem})
		n["status"] = map[string]any{"allocatable": map[string]any{"cpu": "2", "memory": "4Gi"}, "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
		return n
	}
	row := func(name, from, to string) PlanChange {
		return PlanChange{Cluster: ClusterWorkload, Name: name, From: from, To: to, Class: ClassChart}
	}
	sandboxes, one := row(FeatureSandbox, "0.3.2", "0.3.3"), []map[string]any{node("a")}
	full := []map[string]any{busyPod("a", "2", "1Gi")}
	in, _ := nativeFixture(t)
	for name, c := range map[string]struct {
		row         PlanChange
		nodes, pods []map[string]any
		want        string
	}{
		"full":                       {sandboxes, one, full, "a has 0m and 3072 MiB (100m and 0 MiB missing)"},
		"1m short":                   {sandboxes, one, []map[string]any{busyPod("a", "1901m", "1Gi")}, "(1m and 0 MiB missing)"},
		"exact":                      {sandboxes, one, []map[string]any{busyPod("a", "1900m", "4032Mi")}, ""},
		"1 MiB short":                {sandboxes, one, []map[string]any{busyPod("a", "1", "4033Mi")}, "(0m and 1 MiB missing)"},
		"room on a second machine":   {sandboxes, []map[string]any{node("a"), node("b")}, full, ""},
		"the gateway needs 110m":     {row(servicesGateway, "0.5.4", "0.5.5"), one, []map[string]any{busyPod("a", "1900m", "1Gi")}, "(10m and 0 MiB missing)"},
		"a move that rolls no proxy": {row(FeatureSandbox, "0.3.0", "0.3.2"), one, full, ""},
		"the voters alone":           {row(FeatureVault, "0.5.0", "0.5.1"), one, full, ""},
		"new voters and native edge": {row(FeatureVault, "0.5.0", "0.5.2"), one, full, "(100m and 0 MiB missing)"},
		"native edge fits":           {row(FeatureVault, "0.5.1", "0.5.2"), one, []map[string]any{busyPod("a", "1900m", "3968Mi")}, ""},
		"the stores stop first":      {row("registry", "0.3.1", "0.3.2"), one, full, ""},
		"CAPMOX":                     {PlanChange{Name: "images.capmox", From: "a", To: "b", Class: ClassProviderImage}, one, full, "(10m and 0 MiB missing)"},
		"no machine to measure":      {sandboxes, nil, full, ""},
	} {
		got := in.updateRoomProblem([]PlanChange{c.row}, c.nodes, c.pods)
		if c.want == "" && got != "" || !strings.Contains(got, c.want) || got != "" && !strings.Contains(got, "Add a system machine or give them more, press Apply this release") {
			t.Errorf("%s: %q", name, got)
		}
	}
	in.Status.Vault.Native = VaultNativeRecord{} // configured, not yet enrolled
	if got := in.updateRoomProblem([]PlanChange{row(FeatureVault, "0.5.0", "0.5.2")}, one, full); got != "" {
		t.Errorf("upgrade without an enrolled edge needs no extra room: %s", got)
	}
}

// An upgrade whose pods find no room is refused by the plan and by the first run, which then has not started it. One that has
// started is not asked.
func TestUpgradeNeedsRoomForItsPods(t *testing.T) {
	p, _ := oneMember(t) // 0.16.1 to this build's BOM, which moves CAPMOX
	p.wl.put(seedNS+"default/pods/busy", busyPod(ClusterName+"-system-pve1", "2", "1Gi"))
	_, in, sec := p.state.snapshot()
	plan := func() (Plan, string) {
		pl := must(PlanFor(in, ""))
		pl.NeedRecord(t.Context(), in, sec, RollSite{})
		return pl, strings.Join(append(pl.Blocking, pl.Upgrade.Blocking...), " ")
	}
	if _, why := plan(); strings.Contains(why, CodeCapacityShort) {
		t.Errorf("an upgrade that has started: %s", why)
	}
	in.Status.TargetBOM = nil
	if pl, why := plan(); pl.Upgrade.Allowed || !strings.Contains(why, CodeCapacityShort+": ") || !strings.Contains(why, "pc-platform-system-pve1 has 0m") {
		t.Errorf("the plan: %q", why)
	}
	_, wl := RollClients(t.Context(), in, sec)
	proxy := []PlanChange{{Cluster: ClusterWorkload, Name: FeatureSandbox, From: "0.3.2", To: "0.3.3", Class: ClassChart}}
	for mode, refused := range map[string]bool{SandboxShared: true, SandboxSeparate: false} {
		in.Spec.Sandbox = sharedSandbox()
		in.Spec.Sandbox.Placement = mode
		if why, err := in.readUpdateRoom(t.Context(), wl, proxy); err != nil || (why != "") != refused {
			t.Errorf("sandboxes %s: %q %v", mode, why, err)
		}
	}
	validate := func(began bool) string {
		p.only(StageValidate)
		p.again(StageValidate)
		p.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.Began, run.FromPhase = began, PhaseReady })
		return p.once()
	}
	if end := validate(false); end != "complete" {
		t.Errorf("a run that goes on with the upgrade: %s: %s", end, p.stage(StageValidate).Message)
	}
	writes := p.k8sWrites()
	if end := validate(true); end != "fail:"+CodeCapacityShort || p.k8sWrites() != writes {
		t.Fatalf("the run that begins it: %s: %s", end, p.stage(StageValidate).Message)
	}
	if _, in, _ := p.state.snapshot(); in.Status.TargetBOM != nil || in.Status.Phase != PhaseReady {
		t.Errorf("the upgrade counts as started: %+v %s", in.Status.TargetBOM, in.Status.Phase)
	}
}

// unplaced is a pod of a Deployment as the scheduler leaves it on a full site.
func unplaced(ns, deployment, group string, labels map[string]any) map[string]any {
	labels["pod-template-hash"] = "6c5f9d"
	pod := meta(deployment+"-6c5f9d-abcde", labels)
	m := pod["metadata"].(map[string]any)
	m["namespace"], m["ownerReferences"] = ns, []any{map[string]any{"kind": "ReplicaSet", "name": deployment + "-6c5f9d"}}
	pod["spec"] = map[string]any{"nodeSelector": map[string]any{GroupLabel: group}}
	pod["status"] = map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "PodScheduled", "status": "False", "reason": "Unschedulable",
		"message": "0/9 nodes are available: 1 Insufficient cpu, 8 node(s) had untolerated taint(s) {private: words}. preemption: 0/9 nodes are available: 1 Insufficient cpu."}}}
	return pod
}

func TestPodUnplaced(t *testing.T) {
	pod := unplaced("sandbox-system", "sandbox-proxy", GroupSystem, map[string]any{})
	got := podUnplaced(pod)
	if !strings.HasPrefix(got, " Deployment sandbox-system/sandbox-proxy has a pod that no machine has room for (Insufficient cpu). Add a system machine or give them more") || strings.Contains(got, "private") {
		t.Error(got)
	}
	if len([]rune(got)) > 380 { // the run's message keeps 400 with the Application's name
		t.Errorf("%d characters", len([]rune(got)))
	}
	cond(pod, "PodScheduled")["message"] = "persistentvolumeclaim \"private\" not found"
	if got := podUnplaced(pod); !strings.Contains(got, "finds no machine") || strings.Contains(got, "private") || strings.Contains(got, "Add a") {
		t.Error(got)
	}
	pod["spec"].(map[string]any)["nodeName"] = "a"
	if got := podUnplaced(pod); got != "" {
		t.Error(got)
	}
}

// The run that waits says which pod has no machine, and why, and what to do. An image that cannot be pulled goes first.
func TestWaveNamesAPodWithoutRoom(t *testing.T) {
	p := newPlatform(t, RunApply)
	p.only(stageWorkloadPlatform)
	p.seed.unsynced[kamajiApp] = true
	labels := map[string]any{"app.kubernetes.io/instance": "kamaji"}
	p.wl.put(etcdPods+"kamaji-6c5f9d-abcde", unplaced("kamaji-system", "kamaji", groupKamaji, labels))
	if end := p.until(6); end != "defer:waiting_workload_platform" {
		t.Fatalf("end %s", end)
	}
	s := p.stage(stageWorkloadPlatform)
	for _, msg := range []string{s.Message, item(s, kamajiApp).Message} {
		if !strings.Contains(msg, "Deployment kamaji-system/kamaji has a pod that no machine has room for (Insufficient cpu). Add a kamaji machine or give them more") {
			t.Errorf("no reason: %q", msg)
		}
	}
	p.leaks(t, "private: words")
	p.wl.put(etcdPods+"kamaji-old", blockedPull("kamaji-old", map[string]any{"app.kubernetes.io/instance": "kamaji"}, "clastix/kamaji:v1", "ErrImagePull"))
	if p.once(); !strings.Contains(p.stage(stageWorkloadPlatform).Message, "cannot pull clastix/kamaji:v1") {
		t.Error(p.stage(stageWorkloadPlatform).Message)
	}
}

// An upgrade that has started takes a system machine on another Proxmox node, which replaces none. Before it starts, and for
// every other template, the check stays as it was.
func TestStartedUpgradeTakesASystemMachineMore(t *testing.T) {
	res := func(kind, name string) map[string]any {
		return map[string]any{"kind": kind, "name": name, "status": "OutOfSync", "requiresPruning": false}
	}
	kcp := map[string]any{"kind": "KubeadmControlPlane", "name": "pc-platform-cp", "status": "Synced"}
	added := []any{kcp, res("ProxmoxMachineTemplate", "pc-platform-system-pve2-ffffffff"), res("KubeadmConfigTemplate", "pc-platform-system-pve2-ffffffff"), res("MachineDeployment", "pc-platform-system-pve2")}
	for name, c := range map[string]struct {
		began     bool
		resources []any
		refused   string
	}{
		"started":                     {false, added, ""},
		"not started":                 {true, added, "system on pve2 (not built there yet)"},
		"another size with it":        {false, append(slices.Clone(added), res("ProxmoxMachineTemplate", "pc-platform-system-pve1-ffffffff")), "pc-platform-system-pve1-ffffffff is new or would change"},
		"another group's new machine": {false, append(slices.Clone(added), res("ProxmoxMachineTemplate", "pc-platform-kamaji-pve1-ffffffff")), "pc-platform-kamaji-pve1-ffffffff is new or would change"},
	} {
		t.Run(name, func(t *testing.T) {
			p, _, to := upgrading(t)
			p.start(t, "", "")
			p.mutate(func(run *Run, in *Installation, _ *Secrets) {
				run.Began = c.began
				g := in.group(GroupSystem)
				g.Nodes, g.Count = []string{"pve1", "pve2"}, 2
			})
			p.seed.resources[ClusterName] = c.resources
			end := p.until(6)
			msg := p.stage(stageCluster).Message
			if c.refused != "" {
				if end != "fail:"+CodeUnexpectedRollout || !strings.Contains(msg, c.refused) {
					t.Fatalf("end %s: %s", end, msg)
				}
				return
			}
			if strings.HasPrefix(end, "fail:") || !p.receipt(stageCluster).RolloutChecked {
				t.Fatalf("end %s: %s", end, msg)
			}
			_, in, sec := p.state.snapshot()
			pl := Plan{Target: to, Upgrade: &Upgrade{To: to, InProgress: true, Allowed: true}}
			if pl.NeedRecord(t.Context(), in, sec, RollSite{}); len(pl.Blocking) != 0 {
				t.Errorf("the plan of the next apply: %q", pl.Blocking)
			}
		})
	}
}
