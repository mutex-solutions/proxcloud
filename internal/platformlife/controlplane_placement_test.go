package platformlife

import (
	"bytes"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// These pins exist only in the test. The active BOM does not have this capability.
func spreadBOM(t *testing.T, b *BOM) {
	t.Helper()
	chart := &comp(t, b, ClusterSeed, ClusterName).Chart
	chart.Version, chart.Digest = "0.3.5", "sha256:"+strings.Repeat("a", 64)
	b.Images.CAPMOX = "ghcr.io/mutex-solutions/proxcloud-capmox:v0.9.2-pc.6@sha256:" + strings.Repeat("b", 64)
}

func TestControlPlanePlacement(t *testing.T) {
	in := validInstallation(t)
	cp := &in.Spec.Clusters[0].ControlPlane
	cp.Nodes, cp.Replicas = []string{"pve1", "pve4", "pve5"}, 3
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := in.ControlPlaneCountProblems(); len(got) != 1 || !strings.Contains(got[0], "digest-pinned seed") {
		t.Fatalf("production BOM accepted spread: %v", got)
	}
	withCurrentBOM(t, func(b *BOM) { spreadBOM(t, b) })
	if got := in.ControlPlaneCountProblems(); len(got) != 0 {
		t.Fatal(got)
	}
	want := []string{"pve1", "pve2", "pve3", "pve4", "pve5"}
	if !slices.Equal(in.ClusterNodes(), want) || !slices.Equal(in.PlatformNodes(), want) {
		t.Fatal("control-plane-only hosts missing from placement")
	}
	need, _ := in.PlannedMemoryMiB()
	if need["pve4"] != 8192 || need["pve5"] != 8192 || need["pve1"] != 16384 {
		t.Fatalf("capacity with one spare per host: %v", need)
	}
	if got := siteUnits(in.Spec.platformCluster()); len(got) != 6 || got[2].Node != "pve5" || got[2].Machines != 1 || len(rollUnits(in.Spec.platformCluster())) != 4 {
		t.Fatalf("roll sites: %+v", got)
	}
	for _, bad := range [][]string{{"pve1", "pve4"}, {"pve1", "pve1", "pve2"}, {"pve1", "PVE2", "pve3"}, {"pve1", "pve2", "pve-"}, {"pve2", "pve3", "pve1"}} {
		m := *cp
		m.Nodes = bad
		if m.checkHosts() == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	if err := (Machine{Node: cp.Node, Nodes: cp.Nodes, Replicas: 1}).checkHosts(); err == nil {
		t.Error("one replica accepted")
	}
	in.Spec.NodeImage = NodeImage{Mode: ImageTemplates, Templates: map[string]int{"pve1": 9010, "pve2": 9011, "pve3": 9012, "pve4": 9013}}
	if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "pve5") {
		t.Fatalf("missing template: %v", err)
	}
	in.Spec.NodeImage.Templates["pve5"] = 9014
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, g := range in.Spec.Clusters[0].NodeGroups {
		g.Nodes[0] = "pve1"
	}
	in.Spec.Network.Mode, in.Spec.Network.Bridge = NetworkRouted, "pcplat0"
	if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "one Proxmox node") {
		t.Fatalf("routed: %v", err)
	}
	old := validInstallation(t)
	old.Status.Clusters = []ClusterStatus{{Name: ClusterName}}
	if !slices.Contains(FixedChanges(old, in), "spec.clusters[0].controlPlane.nodes") {
		t.Error("placement changed after first cluster sync")
	}
}

func TestControlPlanePlacementRender(t *testing.T) {
	in := renderInput()
	in.Cluster.ControlPlaneReplicas, in.Cluster.ControlPlaneNodes = 3, []string{"pve1", "pve2", "pve3"}
	b := copyBOM(embedded(t))
	spreadBOM(t, b)
	for name, mut := range map[string]func(*BOM){
		"old seed chart": func(b *BOM) {
			comp(t, b, ClusterSeed, ClusterName).Chart.Version = "0.3.4"
			b.TenantCharts.Kubernetes.Version = "0.3.5"
		},
		"unpublished chart":      func(b *BOM) { comp(t, b, ClusterSeed, ClusterName).Chart.Digest = "pending" },
		"other chart repository": func(b *BOM) { comp(t, b, ClusterSeed, ClusterName).Chart.Repo = "example.org/charts" },
		"old provider":           func(b *BOM) { b.Images.CAPMOX = strings.Replace(b.Images.CAPMOX, "pc.6", "pc.5", 1) },
		"pending provider":       func(b *BOM) { b.Images.CAPMOX = strings.Split(b.Images.CAPMOX, "@")[0] + "@pending" },
		"other provider":         func(b *BOM) { b.CAPI.Seed.Infrastructure = "proxmox:v0.10.0" },
	} {
		bad := copyBOM(b)
		mut(bad)
		if _, err := ClusterValues(bad, in); err == nil {
			t.Error(name)
		}
	}
	for _, id := range []int{0, 9100, 9999, 1000000000} {
		in.Templates["pve3"] = id
		if _, err := ClusterValues(b, in); err == nil {
			t.Errorf("accepted invalid template %d", id)
		}
	}
	in.Templates["pve3"] = 9102
	values, err := ClusterValues(b, in)
	if err != nil {
		t.Fatal(err)
	}
	const pins = "pve1=9100,pve2=9101,pve3=9102"
	k := dig(values, "controlPlane", "kubeadm").(map[string]any)
	if k["machineImageId"] != pins || k["placement"] != localPlacement {
		t.Fatal(k)
	}
	in.Cluster.Roll = &Roll{FromTemplates: map[string]int{"pve1": 8100, "pve2": 8101, "pve3": 8102}}
	old, err := ClusterValues(b, in)
	if err != nil || str(old, "controlPlane", "kubeadm", "machineImageId") != "pve1=8100,pve2=8101,pve3=8102" {
		t.Fatalf("roll step zero: %v %v", old, err)
	}
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	render := func() ([]byte, error) {
		cmd := exec.Command(helm, "template", ClusterName, "../../deploy/charts/proxmox-kamaji-cluster", "-f", "-")
		cmd.Stdin = bytes.NewReader(yamlDoc(t, values))
		return cmd.CombinedOutput()
	}
	template := func() string {
		out, err := render()
		if err != nil {
			t.Fatalf("helm: %v %s", err, out)
		}
		var name, ref string
		for _, o := range yamlObjects(t, out) {
			if o["kind"] == "KubeadmControlPlane" {
				ref = str(o, "spec", "machineTemplate", "spec", "infrastructureRef", "name")
				if dig(o, "spec", "replicas") != 3 || !strings.Contains(fmt.Sprint(o), "topology.kubernetes.io/zone={{ ds.meta_data.proxcloud_node }}") {
					t.Error("zone must come from the clone host")
				}
			}
			if o["kind"] != "ProxmoxMachineTemplate" || !strings.HasPrefix(str(o, "metadata", "name"), ClusterName+"-cp-") {
				continue
			}
			name = str(o, "metadata", "name")
			spec := dig(o, "spec", "template", "spec").(map[string]any)
			if spec["templateID"] != -2 || spec["sourceNode"] != localPlacement || !reflect.DeepEqual(spec["allowedNodes"], []any{"pve1", "pve2", "pve3"}) || str(o, "spec", "template", "metadata", "annotations", "vm.proxcloud.io/control-plane-templates") != k["machineImageId"] {
				t.Errorf("template %v", o)
			}
		}
		if name == "" || name != ref {
			t.Fatalf("template=%q ref=%q", name, ref)
		}
		return name
	}
	first := template()
	k["machineImageId"] = "pve1=9100,pve2=9101,pve3=9202"
	if template() == first {
		t.Error("changing only the third template must roll the control plane")
	}
	for _, bad := range []string{"pve1=9100", "pve1=9100,pve2=9101,pve2=9102", "pve1=9100,pve2=9101,pve3=9100", "pve1=9100,pve2=9101,pve3=bad"} {
		k["machineImageId"] = bad
		if _, err := render(); err == nil {
			t.Errorf("chart accepted %s", bad)
		}
	}
	k["machineImageId"] = pins
	delete(k, "placement")
	if _, err := render(); err == nil {
		t.Error("accepted spread without capability")
	}
}

func TestControlPlanePlacementObserved(t *testing.T) {
	cp := Machine{Node: "pve1", Nodes: []string{"pve1", "pve2", "pve3"}, Replicas: 3}
	var machines, infra []map[string]any
	for _, n := range cp.Nodes {
		machines = append(machines, map[string]any{"metadata": map[string]any{"labels": map[string]any{"cluster.x-k8s.io/control-plane": ""}}, "spec": map[string]any{"infrastructureRef": map[string]any{"name": n}}})
		infra = append(infra, map[string]any{"metadata": map[string]any{"name": n, "annotations": map[string]any{"vm.proxcloud.io/local-node": n, "vm.proxcloud.io/control-plane-templates": "pve1=9100,pve2=9101,pve3=9102"}}, "status": map[string]any{"proxmoxNode": n}})
	}
	ids := renderInput().Templates
	if why := cp.placementPending(machines, infra, ids); why != "" {
		t.Fatal(why)
	}
	if cp.placementPending(machines, infra[:2], ids) == "" {
		t.Error("missing machine accepted")
	}
	ids["pve3"]++
	if cp.placementPending(machines, infra, ids) == "" {
		t.Error("old template accepted")
	}
	ids["pve3"]--
	infra[2]["status"] = map[string]any{"proxmoxNode": "pve1"}
	if cp.placementPending(machines, infra, ids) == "" {
		t.Error("co-located machines accepted")
	}
}
