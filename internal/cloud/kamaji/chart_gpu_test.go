package kamaji

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// kubeVipDigest is what chart 0.3.6 adds to the name of the same kube-vip image.
var kubeVipDigest = regexp.MustCompile(`(kube-vip:v0\.8\.9)@sha256:[0-9a-f]{64}`)

// A cluster without a GPU group gets from this chart what 0.3.2 gave it, byte for byte but for the chart's own version on
// the Deployment of the control plane, the kube-vip digest and the autoscaler's kubeconfig watcher. No worker changes.
// The sums are of `helm template pc-c-1 -n pc-p1 --api-versions cilium.io/v2` (Helm goldenHelm) of the chart 0.3.2 as
// published (the digest that the 0.18.0-rc.1 platform BOM pins).
func TestChartWithoutGPUsIsThePublishedChart(t *testing.T) {
	// Counts that are no whole number: 0 for one that is missing, and a fraction is cut. Only a group with GPUs refuses them.
	odd := strings.Replace(fmt.Sprintf(placementGroup, "none", "pve1=9210", 1), "    machineCount: 1\n", "", 1) +
		strings.Replace(fmt.Sprintf(placementGroup, "half", "pve1=9210,pve2=9211", 1), "machineCount: 1\n", "machineCount: 1.5\n", 1)
	stamp := func(version string) string { return `{proxcloud.io/cluster-chart: "` + version + `"}` }
	for name, tc := range map[string]struct {
		values, sum string
	}{
		"defaults":   {"{}\n", "82bc4b7a391270d8a331dbd6cb56b7279902912cb2998f6bcd0bc38a62996471"},
		"tenant":     {oldTenant, "a2ac109dca3de24d7c8fe0c879197ef89057c9f7d9540ae91b2c2c61c4f5e1e6"},
		"platform":   {oldPlatform, "3773453434a6ce1bb2eea450b814ba5f1f56db8643fd3550d6adcfacf8a781e4"},
		"autoscaled": {placementValues(autoscaledGroup) + "machineHealthCheck: {nodeStartupTimeoutSeconds: 1800}\n", "f28ba2875bb2337617569be041a90d1d8b25479ec53f7e33dc0b1c1159b8ed3a"},
		"odd counts": {placementValues(odd), "8101d98b2223fbe56b375ac38519a3fd18df1438929616ad4043736a92c8bb5c"},
		"every add-on": {"addons: {certManager: {enabled: true}, nginxGatewayFabric: {enabled: true}}\n" +
			"proxmox: {metallb: {speakerTolerations: [{key: a, operator: Exists}]}, rwx: {server: 192.0.2.5, share: /x}}\n", "1ab0dc7456ddc1b37f424f4fd686dcec02410bdd5ed59301acb4bf02aba4afe9"},
	} {
		out, err := renderCluster(t, tc.values)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(out, stamp("0.3.7")); n > 1 || (n == 0) != (name == "platform") {
			t.Fatalf("%s: %d version stamps", name, n)
		}
		old := kubeVipDigest.ReplaceAllString(strings.Replace(out, stamp("0.3.7"), stamp("0.3.2"), 1), "$1")
		if name == "autoscaled" {
			watch := regexp.MustCompile(`      shareProcessNamespace: true\n      initContainers:\n        - name: kubeconfig-reload\n(          [^\n]*\n)+`)
			old = without(t, old, watch.FindString(old), "        - {name: reload, emptyDir: {medium: Memory}}\n")
		}
		if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(old))); sum != tc.sum {
			t.Errorf("%s: the render is sha256 %s, the published chart 0.3.2 rendered %s\n%s", name, sum, tc.sum, out)
		}
		if empty, err := renderCluster(t, strings.ReplaceAll(tc.values, "    machineFlavor:", "    machineGPUs: {}\n    machineFlavor:")); err != nil || empty != out {
			t.Errorf("%s: an empty machineGPUs changes the render (%v)", name, err)
		}
	}
}

// gpuGroup is a group with cards on two Proxmox nodes. gpus is its machineGPUs, more its other keys.
func gpuGroup(gpus, more string) string {
	return fmt.Sprintf(placementGroup, "gpu", "pve1=9310,pve2=9311", 2) + "    machineGPUs: " + gpus + "\n" + more
}

const (
	twoCards      = "{mapping: k8s-nvidia-3090, count: 2, model: nvidia-3090, taint: true}"
	fromZero      = "    autoscale: true\n    machineCountMin: 0\n    machineCountMax: 3\n"
	gpuToleration = `{"effect":"NoSchedule","key":"nvidia.com/gpu","operator":"Exists"}`
)

var ordinaryGroup = fmt.Sprintf(placementGroup, "workers", "pve1=9210", 1)

// proxyValues is the add-on's values document, "" when the add-on is not rendered.
func proxyValues(objs []map[string]any, addon string) string {
	s, _ := dig(find(objs, "HelmChartProxy", "pc-c-1-"+addon), "spec", "valuesTemplate").(string)
	return s
}

// named is the one object of the kind whose name starts with prefix.
func named(t *testing.T, objs []map[string]any, kind, prefix string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, o := range objs {
		if o["kind"] == kind && strings.HasPrefix(digStr(o, "metadata", "name"), prefix) {
			found = append(found, o)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d of %s %s*", len(found), kind, prefix)
	}
	return found[0]
}

// What a group with cards is made of: the annotation that carries the cards to every machine, the labels and the taint on
// its nodes, machines that are deleted before their replacement is made, and in the cluster the admission plugin, the
// toleration of MetalLB's speaker and the device plugin. The group beside it keeps every byte.
func TestChartGPUGroup(t *testing.T) {
	plain := mustRenderCluster(t, placementValues(ordinaryGroup))
	objs := mustRenderCluster(t, placementValues(ordinaryGroup+gpuGroup(twoCards, "    nodeLabels: {nvidia.com/gpu.present: \"false\", team: a}\n")))
	for _, kind := range []string{"ProxmoxMachineTemplate", "KubeadmConfigTemplate", "MachineDeployment"} {
		if a, b := named(t, plain, kind, "pc-c-1-workers-pve1"), named(t, objs, kind, "pc-c-1-workers-pve1"); !reflect.DeepEqual(a, b) {
			t.Errorf("a GPU group changes the %s of the group beside it:\n%v\n%v", kind, a, b)
		}
	}

	for _, node := range []string{"pve1", "pve2"} {
		machine := named(t, objs, "ProxmoxMachineTemplate", "pc-c-1-gpu-"+node+"-")
		if got, want := dig(machine, "spec", "template", "metadata"), any(map[string]any{"annotations": map[string]any{"vm.proxcloud.io/hostpci": "k8s-nvidia-3090:2"}}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: machine metadata %v, want %v", node, got, want)
		}
		registration := dig(named(t, objs, "KubeadmConfigTemplate", "pc-c-1-gpu-"+node+"-"), "spec", "template", "spec", "joinConfiguration", "nodeRegistration").(map[string]any)
		if got, want := registration["taints"], any([]any{map[string]any{"key": "nvidia.com/gpu", "value": "present", "effect": "NoSchedule"}}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: taints %v, want %v", node, got, want)
		}
		labels := registration["kubeletExtraArgs"].([]any)[1].(map[string]any)["value"]
		if want := "cluster-api/accelerator=nvidia-3090,nvidia.com/gpu.present=true,proxcloud.io/gpu-model=nvidia-3090,proxcloud.io/node-group=gpu,team=a," +
			"topology.kubernetes.io/region=example,topology.kubernetes.io/zone=" + node; labels != want {
			t.Errorf("%s: labels\n got %v\nwant %v", node, labels, want)
		}
		md := find(objs, "MachineDeployment", "pc-c-1-gpu-"+node)
		if got, want := dig(md, "spec", "rollout", "strategy"), any(map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxSurge": 0, "maxUnavailable": 1}}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: strategy %v, want delete first", node, got)
		}
	}

	admission := func(objs []map[string]any) []any {
		l, _ := dig(find(objs, "KamajiControlPlane", "pc-c-1-kamaji-cp"), "spec", "admissionControllers").([]any)
		return l
	}
	if got, want := admission(objs), append(slices.Clone(admission(plain)), "ExtendedResourceToleration"); !reflect.DeepEqual(got, want) {
		t.Errorf("admission plugins %v, want %v", got, want)
	}
	if got, want := proxyValues(objs, "metallb"), strings.Replace(proxyValues(plain, "metallb"), `"speaker":{"frr":{"enabled":false}}`,
		`"speaker":{"frr":{"enabled":false},"tolerations":[`+gpuToleration+`]}`, 1); got != want || got == proxyValues(plain, "metallb") {
		t.Errorf("MetalLB's values\n got %s\nwant %s", got, want)
	}
	if proxyValues(plain, "nvidiadeviceplugin") != "" {
		t.Error("a cluster without cards gets the device plugin")
	}
	plugin, _ := find(objs, "HelmChartProxy", "pc-c-1-nvidiadeviceplugin")["spec"].(map[string]any)
	if plugin["chartName"] != "nvidia-device-plugin" || plugin["repoURL"] != "https://nvidia.github.io/k8s-device-plugin" || plugin["version"] != "0.20.2" ||
		plugin["namespace"] != "nvidia-device-plugin" || plugin["valuesTemplate"] != `{"tolerations":[{"operator":"Exists"}]}` {
		t.Errorf("device plugin %v", plugin)
	}

	// The portal names the picks it knows; the plugin is on until somebody turns it off.
	picks := "addons: {metricsServer: {enabled: true}}\n"
	if proxyValues(mustRenderCluster(t, placementValues(ordinaryGroup+gpuGroup(twoCards, ""))+picks), "nvidiadeviceplugin") == "" {
		t.Error("the portal's add-on block turns the device plugin off")
	}
	off := mustRenderCluster(t, placementValues(ordinaryGroup+gpuGroup(twoCards, ""))+"addons: {nvidiaDevicePlugin: {enabled: false}}\n")
	if proxyValues(off, "nvidiadeviceplugin") != "" || !slices.Contains(admission(off), any("ExtendedResourceToleration")) {
		t.Error("the add-on off: no device plugin, and the rest as before")
	}

	// Values that name the plugin and the toleration already: neither is there twice.
	twice := mustRenderCluster(t, placementValues(ordinaryGroup+gpuGroup(twoCards, ""))+"kamajiControlPlane: {admissionControllers: [NodeRestriction, ExtendedResourceToleration]}\n"+
		"proxmox: {metallb: {speakerTolerations: ["+gpuToleration+"]}}\n")
	if got, want := admission(twice), []any{"NodeRestriction", "ExtendedResourceToleration"}; !reflect.DeepEqual(got, want) || strings.Count(proxyValues(twice, "metallb"), gpuToleration) != 1 {
		t.Errorf("named in the values too: admission plugins %v, MetalLB %s", got, proxyValues(twice, "metallb"))
	}

	// Without the taint: a cluster of GPU groups alone runs DNS and the add-ons there, and nothing has to tolerate anything.
	alone := mustRenderCluster(t, placementValues(gpuGroup(strings.Replace(twoCards, "taint: true", "taint: false", 1), "")))
	if registration := dig(named(t, alone, "KubeadmConfigTemplate", "pc-c-1-gpu-pve1-"), "spec", "template", "spec", "joinConfiguration", "nodeRegistration").(map[string]any); registration["taints"] != nil {
		t.Errorf("no taint asked for, and the nodes get %v", registration["taints"])
	}
	if !reflect.DeepEqual(admission(alone), admission(plain)) || proxyValues(alone, "metallb") != proxyValues(plain, "metallb") || proxyValues(alone, "nvidiadeviceplugin") == "" {
		t.Errorf("without the taint: admission plugins %v, MetalLB %s", admission(alone), proxyValues(alone, "metallb"))
	}
}

// Templates are immutable: whatever changes the cards has to give another name, or running groups would keep the old ones
// and the apply would fail. Nothing else of the group may rename it.
func TestChartGPUTemplateNames(t *testing.T) {
	names := func(gpus, more string) [2]string {
		objs := mustRenderCluster(t, placementValues(ordinaryGroup+gpuGroup(gpus, more)))
		return [2]string{digStr(named(t, objs, "ProxmoxMachineTemplate", "pc-c-1-gpu-pve1-"), "metadata", "name"),
			digStr(named(t, objs, "KubeadmConfigTemplate", "pc-c-1-gpu-pve1-"), "metadata", "name")}
	}
	base := names(twoCards, "")
	for name, tc := range map[string]struct {
		gpus               string
		machine, bootstrap bool // renamed
	}{
		"count":   {strings.Replace(twoCards, "count: 2", "count: 1", 1), true, false},
		"mapping": {strings.Replace(twoCards, "k8s-nvidia-3090", "k8s-other", 1), true, false},
		"model":   {strings.Replace(twoCards, "model: nvidia-3090", "model: nvidia-4090", 1), false, true},
		"taint":   {strings.Replace(twoCards, "taint: true", "taint: false", 1), false, true},
		"none":    {"{}", true, true},
	} {
		if got := names(tc.gpus, ""); (got[0] != base[0]) != tc.machine || (got[1] != base[1]) != tc.bootstrap {
			t.Errorf("another %s: %v, was %v", name, got, base)
		}
	}
	if got := names(twoCards, fromZero); got != base {
		t.Errorf("autoscaling renames a template: %v, was %v", got, base)
	}
}

// A group from zero: the autoscaler knows the machine it has never seen by the annotations, cards, labels and taint
// included, so it adds one for a pod that asks for a card and none for another pod.
func TestChartGPUGroupFromZero(t *testing.T) {
	const c = "capacity.cluster-autoscaler.kubernetes.io/"
	own := "    taints: [{key: nvidia.com/gpu, value: mine, effect: NoSchedule}, {key: nvidia.com/gpu, effect: NoExecute}, {key: team, value: a, effect: NoSchedule}]\n"
	// The kubelet sets the labels of the cards, so a machine label of one of the names is not what the Node will have. Another wins as before.
	own += "    nodeLabels: {team: a, cluster-api/accelerator: other}\n" +
		"    machineLabels: {team: b, nvidia.com/gpu.present: \"false\", cluster-api/accelerator: other, proxcloud.io/gpu-model: other}\n"
	objs := mustRenderCluster(t, placementValues(ordinaryGroup+gpuGroup(twoCards, fromZero+own)))
	if got, want := autoscaleRows(objs), (map[string]asRow{"gpu-pve1": {-1, "0", "2"}, "gpu-pve2": {-1, "0", "1"}, "workers-pve1": {1, "1", "1"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("shares %v, want %v", got, want)
	}
	got, _ := dig(find(objs, "MachineDeployment", "pc-c-1-gpu-pve1"), "metadata", "annotations").(map[string]any)
	// A taint of the group with the same key and effect gives way: a Node with both is refused, and the machine never joins.
	for key, want := range map[string]string{c + "gpu-type": "nvidia.com/gpu", c + "gpu-count": "2",
		c + "taints": "nvidia.com/gpu=:NoExecute,team=a:NoSchedule,nvidia.com/gpu=present:NoSchedule",
		c + "labels": "cluster-api/accelerator=nvidia-3090,nvidia.com/gpu.present=true,proxcloud.io/gpu-model=nvidia-3090,proxcloud.io/node-group=gpu,team=b,topology.kubernetes.io/region=example,topology.kubernetes.io/zone=pve1"} {
		if got[key] != want {
			t.Errorf("%s\n got %v\nwant %v", key, got[key], want)
		}
	}
	taints, _ := dig(named(t, objs, "KubeadmConfigTemplate", "pc-c-1-gpu-pve1-"), "spec", "template", "spec", "joinConfiguration", "nodeRegistration", "taints").([]any)
	if len(taints) != 3 || digStr(taints[2].(map[string]any), "value") != "present" {
		t.Errorf("the nodes register %v", taints)
	}
	// The group beside it autoscales and has no machineCount: its minimum of 1 or more is the machine that zero and the taint need.
	scaled := strings.Replace(ordinaryGroup, "    machineCount: 1\n", "    autoscale: true\n    machineCountMin: 1\n    machineCountMax: 2\n", 1)
	if got, want := autoscaleRows(mustRenderCluster(t, placementValues(scaled+gpuGroup(twoCards, fromZero)))),
		(map[string]asRow{"gpu-pve1": {-1, "0", "2"}, "gpu-pve2": {-1, "0", "1"}, "workers-pve1": {-1, "1", "2"}}); scaled == ordinaryGroup || !reflect.DeepEqual(got, want) {
		t.Errorf("beside a group that autoscales: shares %v, want %v", got, want)
	}
	if placed := autoscaleRows(mustRenderCluster(t, placementValues(ordinaryGroup+gpuGroup(twoCards, fromZero+"    machinePlacement: {pve1: 0, pve2: 0}\n    machinePlacementMax: {pve2: 3}\n")))); placed["gpu-pve1"] != (asRow{-1, "0", "0"}) || placed["gpu-pve2"] != (asRow{-1, "0", "3"}) {
		t.Errorf("placed shares %v", placed)
	}
}

// What the portal writes is what the chart takes, and what it reads back of a group with GPUs writes the same again: the
// machines of an edit that changes nothing have the same templates.
func TestGPUNodeGroupValuesRoundTrip(t *testing.T) {
	cards := MachineGPUs{Mapping: "k8s-nvidia-3090", Count: 2, Model: "nvidia-3090", Taint: true}
	d := ClusterDefaults{ImageVariants: map[string]map[string]string{"nvidia": {"1.35.10": "pve1=9310,pve2=9311"}}}
	gpu := NodeGroup{Name: "gpu", FlavorID: "g2", ImageVariant: "nvidia", RootVolumeGiB: 60, Cores: 4, MemoryMiB: 8192, Tags: []string{"proxcloud", "g-nvidia-3090x2"}, GPUs: &cards}
	asked, plain := gpu, NodeGroup{Name: "workers", FlavorID: "s", Count: 1, RootVolumeGiB: 30, Cores: 2, MemoryMiB: 4096, ImageID: "pve1=9210"}
	asked.Count = 2
	render := func(groups ...NodeGroup) (map[string]any, []map[string]any) {
		raw, err := json.Marshal(map[string]any{"nodeGroups": NodeGroupValues(d, "1.35.10", groups)}) // as the API server hands it back
		if err != nil {
			t.Fatal(err)
		}
		var values map[string]any
		if err := json.Unmarshal(raw, &values); err != nil {
			t.Fatal(err)
		}
		return values, mustRenderCluster(t, string(raw))
	}
	values, objs := render(plain, asked)
	if got := dig(named(t, objs, "ProxmoxMachineTemplate", "pc-c-1-gpu-pve1-"), "spec", "template", "metadata", "annotations", "vm.proxcloud.io/hostpci"); got != "k8s-nvidia-3090:2" {
		t.Errorf("the cards in the machine template: %v", got)
	}
	// What is left of the group once it is out of the values is its MachineDeployments.
	if got := liveGPUs(find(objs, "MachineDeployment", "pc-c-1-gpu-pve1")); got != (MachineGPUs{Mapping: cards.Mapping, Count: cards.Count, Model: cards.Model}) {
		t.Errorf("the cards on the MachineDeployment: %+v", got)
	}
	if got := liveGPUs(find(objs, "MachineDeployment", "pc-c-1-workers-pve1")); got.Count != 0 {
		t.Errorf("the group without GPUs names cards: %+v", got)
	}
	back := GPUNodeGroups(values)
	if len(back) != 1 || !reflect.DeepEqual(back["gpu"], gpu) {
		t.Fatalf("read back %+v, want %+v", back, gpu)
	}
	if g := GroupPlacements(values); g[0].GPUs != (MachineGPUs{}) || g[1].GPUs != cards {
		t.Errorf("placements %+v", g)
	}
	again := back["gpu"]
	again.Count = 2
	if v, o := render(plain, again); !reflect.DeepEqual(v, values) || !reflect.DeepEqual(o, objs) {
		t.Errorf("written again it differs:\n%v\n%v", v, values)
	}

	// The portal refuses what the chart would not render.
	if err := cards.Validate(); err != nil {
		t.Error(err)
	}
	for name, bad := range map[string]MachineGPUs{"mapping": {Mapping: "a:1", Count: 1, Model: "m"}, "short mapping": {Mapping: "a", Count: 1, Model: "m"}, "no card": {Mapping: "k8s-a", Model: "m"},
		"17 cards": {Mapping: "k8s-a", Count: 17, Model: "m"}, "model": {Mapping: "k8s-a", Count: 1, Model: "RTX 3090"}, "no model": {Mapping: "k8s-a", Count: 1}} {
		if bad.Validate() == nil {
			t.Errorf("%s: %+v passes", name, bad)
		}
		bad.Taint = false
		g := asked
		g.GPUs = &bad
		raw, _ := json.Marshal(map[string]any{"nodeGroups": NodeGroupValues(d, "1.35.10", []NodeGroup{plain, g})})
		if _, err := renderCluster(t, string(raw)); err == nil {
			t.Errorf("%s: the chart renders %+v", name, bad)
		}
	}
	// Another image for one variant leaves the provider's own map alone.
	if e := d.WithImage("nvidia", "1.36.3", "pve1=9600"); e.ImageFor("1.36.3", "nvidia") != "pve1=9600" || e.ImageFor("1.35.10", "nvidia") == "" || d.ImageFor("1.36.3", "nvidia") != "" {
		t.Errorf("%v, %v", e.ImageVariants, d.ImageVariants)
	}
}

// Values that would make machines without a card, nodes that cannot register, a group that loses its machines by a mistyped
// number, or a cluster without a node for its DNS render nothing, and the Application keeps what it has.
func TestChartRefusesBadGPUValues(t *testing.T) {
	with := func(old, new string) string {
		return ordinaryGroup + gpuGroup(strings.Replace(twoCards, old, new, 1), "")
	}
	untainted := strings.Replace(twoCards, "taint: true", "taint: false", 1)
	noMachine := fmt.Sprintf(placementGroup, "workers", "pve1=9210", 0)
	minimum := func(s string) string {
		return ordinaryGroup + gpuGroup(twoCards, strings.Replace(fromZero, "    machineCountMin: 0\n", s, 1))
	}
	for name, tc := range map[string]struct{ groups, want string }{
		"no mapping":            {with("mapping: k8s-nvidia-3090, ", ""), "machineGPUs.mapping"},
		"two in the mapping":    {with("k8s-nvidia-3090", "\"a1:1,b2\""), "machineGPUs.mapping"},
		"mapping is on":         {with("k8s-nvidia-3090", "on"), `machineGPUs.mapping "true"`},
		"mapping is yes":        {with("k8s-nvidia-3090", "yes"), `machineGPUs.mapping "true"`},
		"no count":              {with("count: 2, ", ""), "machineGPUs.count"},
		"no card":               {with("count: 2", "count: 0"), "machineGPUs.count"},
		"more than a VM takes":  {with("count: 2", "count: 17"), "machineGPUs.count"},
		"no model":              {with("model: nvidia-3090, ", ""), "machineGPUs.model"},
		"model is no label":     {with("model: nvidia-3090", "model: RTX 3090"), "machineGPUs.model"},
		"model is yes":          {with("model: nvidia-3090", "model: yes"), `machineGPUs.model "true"`},
		"mistyped taint":        {with("taint: true", "taint: tru"), `machineGPUs.taint "tru": true or false`},
		"tainted and alone":     {gpuGroup(twoCards, ""), "machineGPUs.taint needs a node group without GPUs that has a machine"},
		"tainted, no machine":   {noMachine + gpuGroup(twoCards, ""), "machineGPUs.taint needs a node group without GPUs that has a machine"},
		"zero and alone":        {gpuGroup(untainted, fromZero), `node group "gpu": machineCountMin must be 1 or more`},
		"zero, no machine":      {noMachine + gpuGroup(untainted, fromZero), `node group "gpu": machineCountMin must be 1 or more`},
		"no minimum":            {minimum(""), `node group "gpu": machineCountMin "": a whole number`},
		"mistyped minimum":      {minimum("    machineCountMin: mistyped\n"), `node group "gpu": machineCountMin "mistyped": a whole number`},
		"minimum of -0.5":       {minimum("    machineCountMin: -0.5\n"), `node group "gpu": machineCountMin "-0.5": a whole number`},
		"minimum of \"08\"":     {minimum("    machineCountMin: \"08\"\n"), `node group "gpu": machineCountMin "08": a whole number`},
		"fixed count of \"08\"": {strings.Replace(with("", ""), "machineCount: 2", "machineCount: \"08\"", 1), `node group "gpu": machineCount "08": a whole number`},
		"mistyped fixed count":  {strings.Replace(with("", ""), "machineCount: 2", "machineCount: two", 1), `node group "gpu": machineCount "two": a whole number`},
		"zero without cards":    {ordinaryGroup + gpuGroup("{}", fromZero), `node group "gpu": machineCountMin must be 1 or more`},
		"below zero":            {ordinaryGroup + gpuGroup(twoCards, strings.Replace(fromZero, "Min: 0", "Min: -1", 1)), `node group "gpu": machineCountMin must be 1 or more`},
		"zero and never a node": {ordinaryGroup + gpuGroup(twoCards, strings.Replace(fromZero, "Max: 3", "Max: 0", 1)), `node group "gpu": machineCountMax must be machineCountMin or more, and at least 1`},
	} {
		if out, err := renderCluster(t, placementValues(tc.groups)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want a failure with %q\n%.300s", name, err, tc.want, out)
		}
	}
	kubeadm := "controlPlane: {kind: kubeadm, kubeadm: {endpoint: 192.0.2.10, machineImageId: \"pve1=9100\", machineTags: [pc-platform]}}\n"
	if _, err := renderCluster(t, placementValues(ordinaryGroup+gpuGroup(twoCards, ""))+kubeadm); err == nil || !strings.Contains(err.Error(), "machineGPUs needs controlPlane.kind kamaji") {
		t.Errorf("the platform's own cluster: %v", err)
	}
}
