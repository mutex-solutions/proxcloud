package kamaji

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// machineDeploymentReplicas renders the chart and returns each MachineDeployment's replicas by name.
func machineDeploymentReplicas(t *testing.T, out string) map[string]int {
	t.Helper()
	got := map[string]int{}
	for _, doc := range strings.Split(out, "\n---") {
		var obj struct {
			Kind     string
			Metadata struct{ Name string }
			Spec     struct{ Replicas int }
		}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil || obj.Kind != "MachineDeployment" {
			continue
		}
		got[obj.Metadata.Name] = obj.Spec.Replicas
	}
	return got
}

func placementValues(groups string) string { return "nodeGroups:\n" + groups }

const placementGroup = `  - name: %s
    machineFlavor: small
    machineImageId: "%s"
    machineCores: 2
    machineMemoryMiB: 2048
    machineRootVolume: {diskSize: 30}
    machineTags: [proxcloud]
    machineCount: %d
`

// EvenSplit is the baseline of every group that has no stored placement: it must be the chart's own split, or the
// first edit of an existing cluster would move its workers. One render, a group per (count, number of nodes).
func TestEvenSplitMatchesChart(t *testing.T) {
	var groups strings.Builder
	for count := 0; count <= 15; count++ {
		for n := 1; n <= 6; n++ {
			var pins []string
			for i := 1; i <= n; i++ {
				pins = append(pins, fmt.Sprintf("pve%d=92%02d", i, i))
			}
			fmt.Fprintf(&groups, placementGroup, fmt.Sprintf("g%dn%d", count, n), strings.Join(pins, ","), count)
		}
	}
	got := machineDeploymentReplicas(t, helmTemplate(t, "c", "pc-p1", placementValues(groups.String())))
	if len(got) != 16*21 {
		t.Fatalf("%d MachineDeployments rendered, want %d", len(got), 16*21)
	}
	for count := 0; count <= 15; count++ {
		for n := 1; n <= 6; n++ {
			var nodes []string
			for i := 1; i <= n; i++ {
				nodes = append(nodes, fmt.Sprintf("pve%d", i))
			}
			for node, want := range EvenSplit(count, nodes) {
				if name := fmt.Sprintf("c-g%dn%d-%s", count, n, node); got[name] != want {
					t.Errorf("%s: chart %d, EvenSplit %d", name, got[name], want)
				}
			}
		}
	}
}

// A group with machinePlacement gets exactly those replicas per node, a node the map leaves out gets 0, and the
// machine templates keep their names: placement must never roll a node.
func TestChartPlacement(t *testing.T) {
	const image = "pve1=9201,pve2=9202,pve3=9203"
	even := helmTemplate(t, "c", "pc-p1", placementValues(fmt.Sprintf(placementGroup, "workers", image, 5)))
	placed := helmTemplate(t, "c", "pc-p1", placementValues(fmt.Sprintf(placementGroup, "workers", image, 5)+"    machinePlacement: {pve1: 1, pve3: 4}\n"))
	if got := machineDeploymentReplicas(t, even); got["c-workers-pve1"] != 2 || got["c-workers-pve2"] != 2 || got["c-workers-pve3"] != 1 {
		t.Errorf("even split: %v", got)
	}
	if got := machineDeploymentReplicas(t, placed); got["c-workers-pve1"] != 1 || got["c-workers-pve2"] != 0 || got["c-workers-pve3"] != 4 || len(got) != 3 {
		t.Errorf("placement: %v", got)
	}
	// Only the replicas lines differ.
	a, b := strings.Split(even, "\n"), strings.Split(placed, "\n")
	if len(a) != len(b) {
		t.Fatalf("placement changes the number of rendered lines: %d and %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] && !strings.HasPrefix(strings.TrimSpace(a[i]), "replicas:") {
			t.Errorf("placement changes more than replicas: %q became %q", a[i], b[i])
		}
	}
}

// ArgoCD prunes: a map that does not add up, or that names a node without an image, would delete workers. The render
// fails instead, and the Application keeps what it has.
func TestChartRefusesBadPlacement(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is required in CI, or this test proves nothing")
		}
		t.Skip("helm not installed")
	}
	for name, tc := range map[string]struct{ placement, want string }{
		"sum below the count": {"{pve1: 1, pve2: 1}", "machinePlacement places 2 machines, machineCount is 3"},
		"sum above the count": {"{pve1: 3, pve2: 1}", "machinePlacement places 4 machines, machineCount is 3"},
		"unknown node":        {"{pve1: 2, pve9: 1}", `names node "pve9"`},
		"negative":            {"{pve1: 4, pve2: -1}", "is negative"},
	} {
		f := filepath.Join(t.TempDir(), "values.yaml")
		values := placementValues(fmt.Sprintf(placementGroup, "workers", "pve1=9201,pve2=9202", 3) + "    machinePlacement: " + tc.placement + "\n")
		if err := os.WriteFile(f, []byte(values), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(helm, "template", "c", "../../../deploy/charts/proxmox-kamaji-cluster", "-f", f).CombinedOutput()
		if err == nil || !strings.Contains(string(out), tc.want) {
			t.Errorf("%s: err %v, want a failure with %q\n%s", name, err, tc.want, out)
		}
	}
}

func TestSetPlacement(t *testing.T) {
	group := func() map[string]any {
		return map[string]any{"name": "workers", "machineCount": 3, "machineImageId": "pve1=9201,pve2=9202"}
	}
	g := group()
	if err := SetPlacement(g, map[string]int{"pve1": 3, "pve2": 0}); err != nil {
		t.Fatal(err)
	}
	if p := g["machinePlacement"].(map[string]any); len(p) != 1 || p["pve1"] != 3 {
		t.Errorf("stored %v, want only pve1: 3", p)
	}
	for name, bad := range map[string]map[string]int{
		"empty": {}, "short": {"pve1": 2}, "long": {"pve1": 2, "pve2": 2}, "unknown node": {"pve1": 2, "pve3": 1}, "negative": {"pve1": 4, "pve2": -1},
	} {
		g := group()
		if err := SetPlacement(g, bad); err == nil || g["machinePlacement"] != nil {
			t.Errorf("%s: err %v, stored %v", name, err, g["machinePlacement"])
		}
	}
	// What is stored reads back, and the tenant-facing shape carries it.
	values := map[string]any{"nodeGroups": []any{g}}
	if got := GroupPlacements(values)[0]; got.Placement["pve1"] != 3 || got.Count != 3 || len(got.Nodes()) != 2 {
		t.Errorf("read back %+v", got)
	}
	if got := GroupPlacements(map[string]any{"nodeGroups": []any{group()}})[0].Baseline(); got["pve1"] != 2 || got["pve2"] != 1 {
		t.Errorf("baseline without a stored placement: %v, want the even split", got)
	}
}

func TestImageTemplates(t *testing.T) {
	got := ImageTemplates("pve1=9201, pve2=9202,pve3=,=9204,pve5=abc,bare")
	if len(got) != 2 || got["pve1"] != 9201 || got["pve2"] != 9202 {
		t.Errorf("ImageTemplates = %v, want pve1 and pve2 only", got)
	}
}

func TestChartHasPlacement(t *testing.T) {
	for v, want := range map[string]bool{"0.1.12": false, "0.1.13": true, "0.1.13-rc1": true, "0.2.0": true, "": false, "latest": false} {
		if ChartHasPlacement(v) != want {
			t.Errorf("ChartHasPlacement(%q) = %v", v, !want)
		}
	}
}

// What the placement call sites read off the management cluster.
func TestPlacementReads(t *testing.T) {
	api := newFakeAPI()
	svc := NewWithAPI(api, testCfg(), "svc-1")
	ctx := t.Context()
	spec := testSpec()
	spec.NodeGroups[0].Placement = map[string]int{"pve1": spec.NodeGroups[0].Count}
	if _, err := svc.CreateCluster(ctx, spec, ClusterSecrets{Cloud: map[string]string{"token": "t"}}); err != nil {
		t.Fatal(err)
	}
	// The values carry the decision, and the sync shows it.
	clusters, err := svc.ListClusterValues(ctx)
	if err != nil || len(clusters) != 1 || clusters[0].ID != spec.ID {
		t.Fatalf("ListClusterValues = %v, %v", clusters, err)
	}
	if got := GroupPlacements(clusters[0].Values)[0].Placement; got["pve1"] != spec.NodeGroups[0].Count {
		t.Errorf("stored placement %v", got)
	}
	if got := NodeGroupsFromValues(clusters[0].Values)[0]["placement"]; got == nil {
		t.Error("the synced node group lacks its placement")
	}
	// A patch sees the chart version the cluster itself is pinned to.
	var seen string
	if err := svc.PatchClusterChartValues(ctx, spec.ID, func(_ map[string]any, v string) error { seen = v; return nil }); err != nil || seen != testCfg().ChartVersion {
		t.Errorf("chart version in the patch = %q, %v; want %q", seen, err, testCfg().ChartVersion)
	}
	// A terminating cluster asks Proxmox for nothing more.
	api.apps["argocd/"+spec.ID]["metadata"].(map[string]any)["deletionTimestamp"] = "2026-11-17T00:00:00Z"
	if clusters, _ := svc.ListClusterValues(ctx); len(clusters) != 0 {
		t.Errorf("a deleting cluster is listed: %v", clusters)
	}

	api.mds = []map[string]any{
		{"metadata": map[string]any{"name": spec.ID + "-workers-pve1", "labels": map[string]any{labelNodeGroup: "workers"}},
			"spec": map[string]any{"replicas": float64(2)}, "status": map[string]any{"readyReplicas": float64(2)}},
		{"metadata": map[string]any{"name": spec.ID + "-workers-pve2", "labels": map[string]any{labelNodeGroup: "workers"}},
			"spec": map[string]any{"replicas": float64(2)}, "status": map[string]any{}},
	}
	unready, err := svc.UnreadyReplicas(ctx, spec.ProjectID, spec.ID)
	if err != nil || unready["workers"]["pve1"] != 0 || unready["workers"]["pve2"] != 2 {
		t.Errorf("UnreadyReplicas = %v, %v", unready, err)
	}
	// A group whose name is the start of another's, and node names with a dash: the group comes from the label and the
	// node is what follows "<cluster>-<group>-".
	unreadyMD := func(group, node string, want, ready float64) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": spec.ID + "-" + group + "-" + node, "labels": map[string]any{labelNodeGroup: group}},
			"spec": map[string]any{"replicas": want}, "status": map[string]any{"readyReplicas": ready}}
	}
	api.mds = []map[string]any{
		unreadyMD("work", "pve1", 3, 2), unreadyMD("work", "gpu-pve1", 1, 1),
		unreadyMD("work-gpu", "pve1", 2, 0), unreadyMD("work-gpu", "gpu-pve1", 4, 1),
		// Not the chart's name for its group: left out, never guessed.
		{"metadata": map[string]any{"name": "other-work-pve9", "labels": map[string]any{labelNodeGroup: "work"}}, "spec": map[string]any{"replicas": float64(5)}},
	}
	unready, err = svc.UnreadyReplicas(ctx, spec.ProjectID, spec.ID)
	work, gpu := unready["work"], unready["work-gpu"]
	if err != nil || len(unready) != 2 || len(work) != 2 || work["pve1"] != 1 || work["gpu-pve1"] != 0 || len(gpu) != 2 || gpu["pve1"] != 2 || gpu["gpu-pve1"] != 3 {
		t.Errorf("UnreadyReplicas with prefix names = %v, %v", unready, err)
	}
}

// healthChecks renders the chart and returns each MachineHealthCheck's startup timeout and guard by name.
func healthChecks(t *testing.T, out string) map[string][2]int {
	t.Helper()
	got := map[string][2]int{}
	for _, doc := range strings.Split(out, "\n---") {
		var obj struct {
			Kind     string
			Metadata struct {
				Name        string
				Annotations map[string]string
			}
			Spec struct {
				ClusterName string `yaml:"clusterName"`
				Selector    struct {
					MatchLabels map[string]string `yaml:"matchLabels"`
				}
				Checks struct {
					NodeStartupTimeoutSeconds int `yaml:"nodeStartupTimeoutSeconds"`
				}
				Remediation struct {
					TriggerIf struct {
						UnhealthyLessThanOrEqualTo any `yaml:"unhealthyLessThanOrEqualTo"`
					} `yaml:"triggerIf"`
				}
			}
		}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil || obj.Kind != "MachineHealthCheck" {
			continue
		}
		guard, ok := obj.Spec.Remediation.TriggerIf.UnhealthyLessThanOrEqualTo.(int)
		if !ok {
			t.Errorf("%s: the guard %v is not a number", obj.Metadata.Name, obj.Spec.Remediation.TriggerIf.UnhealthyLessThanOrEqualTo)
		}
		group := strings.TrimPrefix(obj.Metadata.Name, "c-")
		if obj.Spec.ClusterName != "c" || obj.Spec.Selector.MatchLabels[labelNodeGroup] != group || obj.Spec.Selector.MatchLabels[labelClusterName] != "c" {
			t.Errorf("%s selects %v of cluster %q", obj.Metadata.Name, obj.Spec.Selector.MatchLabels, obj.Spec.ClusterName)
		}
		if obj.Metadata.Annotations["argocd.argoproj.io/ignore-healthcheck"] != "true" {
			t.Errorf("%s counts in the Application's health", obj.Metadata.Name)
		}
		got[obj.Metadata.Name] = [2]int{obj.Spec.Checks.NodeStartupTimeoutSeconds, guard}
	}
	return got
}

// A worker that never registers a Node is replaced by a MachineHealthCheck per node group. The guard is a number,
// capped below the group's size: a group whose machines all failed (the production case: 2 of 2) is left alone, and a
// group of one has no check at all. The chart's default renders none, as chart 0.1.13 does.
func TestChartMachineHealthCheck(t *testing.T) {
	groups := fmt.Sprintf(placementGroup, "one", "pve1=9201", 1) + fmt.Sprintf(placementGroup, "two", "pve1=9201,pve2=9202", 2) +
		fmt.Sprintf(placementGroup, "five", "pve1=9201", 5)
	if got := healthChecks(t, helmTemplate(t, "c", "pc-p1", placementValues(groups))); len(got) != 0 {
		t.Errorf("default values render %v", got)
	}
	mhc := func(body string) string { return placementValues(groups) + "machineHealthCheck:\n" + body }
	got := healthChecks(t, helmTemplate(t, "c", "pc-p1", mhc("  nodeStartupTimeoutSeconds: 1800\n")))
	if want := map[string][2]int{"c-two": {1800, 1}, "c-five": {1800, 1}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("guard 1: %v, want %v", got, want)
	}
	got = healthChecks(t, helmTemplate(t, "c", "pc-p1", mhc("  nodeStartupTimeoutSeconds: 900\n  maxUnhealthy: 3\n")))
	if want := map[string][2]int{"c-two": {900, 1}, "c-five": {900, 3}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("guard 3: %v, want %v", got, want)
	}
	for _, bad := range []string{"  nodeStartupTimeoutSeconds: 900\n  maxUnhealthy: \"40%\"\n", "  nodeStartupTimeoutSeconds: 900\n  maxUnhealthy: 0\n",
		"  nodeStartupTimeoutSeconds: -5\n", "  nodeStartupTimeoutSeconds: 15m\n"} {
		f := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(f, []byte(mhc(bad)), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("helm", "template", "c", "../../../deploy/charts/proxmox-kamaji-cluster", "-f", f).CombinedOutput(); err == nil || !strings.Contains(string(out), "machineHealthCheck.") {
			t.Errorf("%q rendered: %v\n%.300s", bad, err, out)
		}
	}
}

// PruneMachineDeployments tells from the values alone which MachineDeployments the chart renders, and deletes the
// others. Its names must be the chart's own, or it would delete one that is still rendered: here the objects on the
// management cluster are the chart's render of the values, and nothing of it may go. Then what may never go: an object
// of another cluster or without the node-group label, anything when the values render no MachineDeployment or name a
// group it cannot read, and anything of an Application that is not this provider's cluster of this project. A group it
// cannot read is also one whose image has a single entry the chart refuses: the chart then renders nothing at all, so
// the object on the node of that entry has no replacement.
func TestPruneMachineDeployments(t *testing.T) {
	ctx := context.Background()
	const id, project = "pc-c-1", "p1"
	workers := fmt.Sprintf(placementGroup, "workers", "pve1=9201,pve2=9202", 3)
	batch := fmt.Sprintf(placementGroup, "batch", "pve1=9201,pve3=9203", 1) // one pin gets 0 replicas, and is rendered
	values := func(groups string) map[string]any {
		var v map[string]any
		if err := yaml.Unmarshal([]byte(placementValues(groups)), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	app := func(v map[string]any) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": id, "namespace": "argocd", "labels": map[string]any{
				LabelManagedBy: ManagedByValue, LabelService: "svc-1", LabelProject: project}},
			"spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": v}}},
		}
	}
	var rendered []map[string]any
	for _, o := range renderedObjects(t, helmTemplate(t, id, NamespaceFor(project), placementValues(workers+batch))) {
		if o["kind"] == "MachineDeployment" {
			rendered = append(rendered, o)
		}
	}
	if len(rendered) != 4 {
		t.Fatalf("the chart rendered %d MachineDeployments, want one per group and pin (4)", len(rendered))
	}
	stray := func(name string, labels map[string]any) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": name, "labels": labels}}
	}
	others := []map[string]any{
		stray("pc-c-2-batch-pve1", map[string]any{labelClusterName: "pc-c-2", labelNodeGroup: "batch"}),
		stray(id+"-byhand-pve1", map[string]any{labelClusterName: id}),
		stray(id+"-nolabels-pve1", map[string]any{}),
		{"metadata": map[string]any{"name": id + "-leaving-pve1", "deletionTimestamp": "2026-12-04T00:00:00Z",
			"labels": map[string]any{labelClusterName: id, labelNodeGroup: "leaving"}}},
	}
	prune := func(a map[string]any, serviceID, projectID string) []string {
		t.Helper()
		api := newFakeAPI()
		api.apps["argocd/"+id] = a
		api.mds = append(append([]map[string]any{}, rendered...), others...)
		gone, err := NewWithAPI(api, testCfg(), serviceID).PruneMachineDeployments(ctx, projectID, id)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{}
		for _, name := range gone {
			want = append(want, "machinedeployments:"+NamespaceFor(projectID)+"/"+name)
		}
		if !slices.Equal(api.deleted, want) {
			t.Errorf("deleted %v, reported %v", api.deleted, gone)
		}
		slices.Sort(gone)
		return gone
	}
	type row struct {
		name               string
		app                map[string]any
		service, projectID string
		want               []string
	}
	cases := []row{
		{"the values the chart rendered: nothing goes", app(values(workers + batch)), "svc-1", project, nil},
		{"a group left the values", app(values(workers)), "svc-1", project, []string{id + "-batch-pve1", id + "-batch-pve3"}},
		// The chart's render has no status: the group's object on pve2 has no ready replica, so the one on pve1 stays
		// (TestPruneKeepsAKeptGroupsMachineDeploymentUntilItsWorkersAreReplaced has the rows with a status).
		{"a pin left a kept group that has no ready worker elsewhere", app(values(fmt.Sprintf(placementGroup, "workers", "pve2=9202", 3) + batch)), "svc-1", project, nil},
		{"a pin left a kept group, and a group left the values", app(values(fmt.Sprintf(placementGroup, "workers", "pve2=9202", 3))), "svc-1", project, []string{id + "-batch-pve1", id + "-batch-pve3"}},
		{"values that render no MachineDeployment", app(values("")), "svc-1", project, nil},
		{"no values", app(nil), "svc-1", project, nil},
		{"a group whose image names no node", app(values(workers + fmt.Sprintf(placementGroup, "batch", "", 1))), "svc-1", project, nil},
		{"another provider's Application", app(values(workers)), "svc-2", project, nil},
		{"another project's Application", app(values(workers)), "svc-1", "p2", nil},
		{"no Application", nil, "svc-1", project, nil},
		{"an Application that is being deleted", func() map[string]any {
			a := app(values(workers))
			a["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-04T00:00:00Z"
			return a
		}(), "svc-1", project, nil},
		{"an Application without the managed-by label", func() map[string]any {
			a := app(values(workers))
			delete(a["metadata"].(map[string]any)["labels"].(map[string]any), LabelManagedBy)
			return a
		}(), "svc-1", project, nil},
		// The chart renders this one, under a name with the space in it: the object on pve2 is not that name's.
		{"an image entry with a space", app(values(fmt.Sprintf(placementGroup, "workers", "pve1=9201, pve2=9202", 3) + batch)), "svc-1", project, nil},
	}
	// One entry of one group's image that is not <node>=<vmid>: the chart fails the render of the whole cluster.
	for _, image := range []string{"pve1=9201,pve2", "pve1=9201,", "pve1=9201;pve2=9202"} {
		groups := fmt.Sprintf(placementGroup, "workers", image, 3) + batch
		f := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(f, []byte(placementValues(groups)), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("helm", "template", id, "../../../deploy/charts/proxmox-kamaji-cluster", "-f", f).CombinedOutput(); err == nil || !strings.Contains(string(out), "is not <node>=<vmid>") {
			t.Errorf("image %q rendered: %v\n%.300s", image, err, out)
		}
		cases = append(cases, row{"an image entry the chart refuses: " + image, app(values(groups)), "svc-1", project, nil})
	}
	for _, c := range cases {
		if got := prune(c.app, c.service, c.projectID); !slices.Equal(got, c.want) {
			t.Errorf("%s: deleted %v, want %v", c.name, got, c.want)
		}
	}
}

// One delete that fails for its own reason must not keep the others: their workers would stay, and be billed, until
// the cluster's next node group edit or upgrade. The names that went come back with the error of the one that did not.
func TestPruneGoesOnPastADeleteThatFailed(t *testing.T) {
	const id, project = "pc-c-1", "p1"
	var values map[string]any
	if err := yaml.Unmarshal([]byte(placementValues(fmt.Sprintf(placementGroup, "workers", "pve1=9201", 1))), &values); err != nil {
		t.Fatal(err)
	}
	api := newFakeAPI()
	api.apps["argocd/"+id] = map[string]any{
		"metadata": map[string]any{"name": id, "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelService: "svc-1", LabelProject: project}},
		"spec":     map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": values}}},
	}
	for _, group := range []string{"batch", "gpu", "spot", "workers"} {
		api.mds = append(api.mds, map[string]any{"metadata": map[string]any{"name": id + "-" + group + "-pve1",
			"labels": map[string]any{labelClusterName: id, labelNodeGroup: group}}})
	}
	refused := errors.New("its own reason")
	api.deleteErr = map[string]error{id + "-batch-pve1": refused}
	gone, err := NewWithAPI(api, testCfg(), "svc-1").PruneMachineDeployments(context.Background(), project, id)
	if want := []string{id + "-gpu-pve1", id + "-spot-pve1"}; !slices.Equal(gone, want) {
		t.Errorf("deleted %v, want %v", gone, want)
	}
	if !errors.Is(err, refused) || !strings.Contains(fmt.Sprint(err), id+"-batch-pve1") {
		t.Errorf("error %v, want the refused delete with the object's name", err)
	}
}

// A node group the values still hold must not lose its workers before it has them elsewhere: an upgrade or an edit
// that moves the group to an image on other nodes leaves its old MachineDeployments unrendered, and deleting them with
// the answer drained every worker of the group at once. An unrendered object of a kept group goes only when the
// group's rendered objects have machineCount ready replicas, each counted up to its own spec.replicas and up to what
// the values place on its node. A group that
// left the values goes at once, as before. The later pass (the sync, a read of the clusters) deletes the kept object
// once the replacements are ready, with no request, and leaves a removed group's objects to the edits.
func TestPruneKeepsAKeptGroupsMachineDeploymentUntilItsWorkersAreReplaced(t *testing.T) {
	ctx := context.Background()
	const id, project = "pc-c-1", "p1"
	group := func(name, image string, count int) map[string]any {
		return map[string]any{"name": name, "machineFlavor": "f", "machineImageId": image, "machineCount": count}
	}
	// JSON numbers, as the management cluster answers them. ready < 0: the object has no status yet.
	md := func(group, node string, replicas, ready float64) map[string]any {
		o := map[string]any{
			"metadata": map[string]any{"name": id + "-" + group + "-" + node, "labels": map[string]any{labelClusterName: id, labelNodeGroup: group}},
			"spec":     map[string]any{"replicas": replicas},
		}
		if ready >= 0 {
			o["status"] = map[string]any{"replicas": replicas, "readyReplicas": ready}
		}
		return o
	}
	deleting := func(o map[string]any) map[string]any {
		o["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-05T00:00:00Z"
		return o
	}
	placed := func(g, placement map[string]any) map[string]any {
		g["machinePlacement"] = placement
		return g
	}
	cards := func(o map[string]any) map[string]any {
		o["metadata"].(map[string]any)["annotations"] = map[string]any{AnnotationGPUs: "k8s-a:1:nvidia-3090"}
		return o
	}
	// The group "workers" (2) ran on pve1 and has moved to an image on pve2 and pve3; "batch" ran on pve1.
	moved := group("workers", "pve2=9302,pve3=9303", 2)
	old := md("workers", "pve1", 2, 2)
	cases := []struct {
		name   string
		groups []any
		mds    []map[string]any
		want   []string // what the edit or the upgrade deletes
		later  []string // what the later pass deletes of the same objects
	}{
		{"moved, the new objects are not made yet", []any{moved}, []map[string]any{old}, nil, nil},
		{"moved, the new objects have no status", []any{moved}, []map[string]any{old, md("workers", "pve2", 1, -1), md("workers", "pve3", 1, -1)}, nil, nil},
		{"moved, no new worker is ready", []any{moved}, []map[string]any{old, md("workers", "pve2", 1, 0), md("workers", "pve3", 1, 0)}, nil, nil},
		{"moved, one of two new workers is ready", []any{moved}, []map[string]any{old, md("workers", "pve2", 1, 1), md("workers", "pve3", 1, 0)}, nil, nil},
		{"moved, the new workers are ready", []any{moved}, []map[string]any{old, md("workers", "pve2", 1, 1), md("workers", "pve3", 1, 1)},
			[]string{id + "-workers-pve1"}, []string{id + "-workers-pve1"}},
		// A rolling replacement holds one worker more than the object asks for: it is not the worker pve3 still lacks.
		{"moved, one node holds two ready workers and asks for one", []any{moved}, []map[string]any{old, md("workers", "pve2", 1, 2), md("workers", "pve3", 1, 0)}, nil, nil},
		// The same where the values place both workers on that node: its share is 2, so only its spec.replicas says that
		// one of its two ready workers is the old machine of the rollout, which goes when the new one has joined.
		{"a pin dropped, the kept node is mid rollout and still asks for one", []any{group("workers", "pve2=9302", 2)},
			[]map[string]any{md("workers", "pve1", 1, 1), md("workers", "pve2", 1, 2)}, nil, nil},
		{"moved, a ready new object is being deleted", []any{moved}, []map[string]any{old, md("workers", "pve2", 1, 1), deleting(md("workers", "pve3", 1, 1))}, nil, nil},
		{"moved to fewer nodes that hold the count already", []any{group("workers", "pve2=9302", 2)}, []map[string]any{md("workers", "pve1", 0, 0), md("workers", "pve2", 2, 2)},
			[]string{id + "-workers-pve1"}, []string{id + "-workers-pve1"}},
		// Two old objects of one group: both stay, and both go.
		{"moved off two nodes, not ready", []any{group("workers", "pve3=9303", 2)}, []map[string]any{md("workers", "pve1", 1, 1), md("workers", "pve2", 1, 1), md("workers", "pve3", 2, 1)}, nil, nil},
		{"moved off two nodes, ready", []any{group("workers", "pve3=9303", 2)}, []map[string]any{md("workers", "pve1", 1, 1), md("workers", "pve2", 1, 1), md("workers", "pve3", 2, 2)},
			[]string{id + "-workers-pve1", id + "-workers-pve2"}, []string{id + "-workers-pve1", id + "-workers-pve2"}},
		{"a group left the values: at once, and not by the later pass", []any{group("workers", "pve1=9201", 2)}, []map[string]any{old, md("batch", "pve1", 1, 1)},
			[]string{id + "-batch-pve1"}, nil},
		{"a group with GPUs left the values: others wait for its cards", []any{group("workers", "pve1=9201", 2)}, []map[string]any{old, cards(md("batch", "pve1", 1, 1))},
			[]string{id + "-batch-pve1"}, []string{id + "-batch-pve1"}},
		{"one group left the values and one moved, not ready", []any{moved}, []map[string]any{old, md("batch", "pve1", 1, 1), md("workers", "pve2", 1, 0), md("workers", "pve3", 1, 0)},
			[]string{id + "-batch-pve1"}, nil},
		{"one group left the values and one moved, ready", []any{moved}, []map[string]any{old, md("batch", "pve1", 1, 1), md("workers", "pve2", 1, 1), md("workers", "pve3", 1, 1)},
			[]string{id + "-workers-pve1", id + "-batch-pve1"}, []string{id + "-workers-pve1"}},
		// Another kept group's ready workers are not this group's.
		{"moved, another group is ready", []any{moved, group("batch", "pve2=9302", 2)}, []map[string]any{old, md("batch", "pve2", 2, 2), md("workers", "pve2", 1, 0)}, nil, nil},
		// A hand-edited machineCount that is not a JSON number is unreadable, not zero: the old object must stay even
		// when the replacements look ready (the chart may still render the group, or render nothing at all).
		{"moved, machineCount is a string", []any{map[string]any{"name": "workers", "machineFlavor": "f", "machineImageId": "pve2=9302,pve3=9303", "machineCount": "2"}},
			[]map[string]any{old, md("workers", "pve2", 1, 1), md("workers", "pve3", 1, 1)}, nil, nil},
		{"one group left the values and one moved with an unreadable count", []any{map[string]any{"name": "workers", "machineFlavor": "f", "machineImageId": "pve2=9302,pve3=9303", "machineCount": "two"}},
			[]map[string]any{old, md("batch", "pve1", 1, 1), md("workers", "pve2", 1, 1), md("workers", "pve3", 1, 1)},
			[]string{id + "-batch-pve1"}, nil},
		{"scaled down on the same nodes: every object is rendered", []any{group("workers", "pve1=9201,pve2=9202", 1)}, []map[string]any{md("workers", "pve1", 1, 1), md("workers", "pve2", 1, 1)}, nil, nil},
		// One edit scales the group from 2 (pve2, pve3) to 1 and moves it to pve1 and pve3. The values place the one
		// worker on pve1 (the even split), and the object on pve3 still asks for the 1 of the older render: its ready
		// worker is about to be scaled away, and with the object on pve2 deleted the group would have none.
		{"scaled down and moved in one edit, the kept node's spec is the older render", []any{group("workers", "pve1=9201,pve3=9203", 1)},
			[]map[string]any{md("workers", "pve2", 1, 1), md("workers", "pve3", 1, 1)}, nil, nil},
		{"scaled down and moved in one edit, the new worker is not ready", []any{group("workers", "pve1=9201,pve3=9203", 1)},
			[]map[string]any{md("workers", "pve2", 1, 1), md("workers", "pve3", 0, 0), md("workers", "pve1", 1, 0)}, nil, nil},
		{"scaled down and moved in one edit, the new worker is ready", []any{group("workers", "pve1=9201,pve3=9203", 1)},
			[]map[string]any{md("workers", "pve2", 1, 1), md("workers", "pve3", 0, 0), md("workers", "pve1", 1, 1)},
			[]string{id + "-workers-pve2"}, []string{id + "-workers-pve2"}},
		// A stored placement is what the values place, not the even split: it keeps the worker on pve3.
		{"scaled down and moved in one edit, the placement keeps the ready worker", []any{placed(group("workers", "pve1=9201,pve3=9203", 1), map[string]any{"pve1": 0, "pve3": 1})},
			[]map[string]any{md("workers", "pve2", 1, 1), md("workers", "pve3", 1, 1)},
			[]string{id + "-workers-pve2"}, []string{id + "-workers-pve2"}},
	}
	for _, c := range cases {
		api := newFakeAPI()
		api.apps["argocd/"+id] = map[string]any{
			"metadata": map[string]any{"name": id, "namespace": "argocd", "labels": map[string]any{
				LabelManagedBy: ManagedByValue, LabelService: "svc-1", LabelProject: project}},
			"spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": map[string]any{"nodeGroups": c.groups}}}},
		}
		api.mds = c.mds
		svc := NewWithAPI(api, testCfg(), "svc-1")
		names := func(deleted []string) []string {
			out := []string{}
			for _, d := range deleted {
				out = append(out, strings.TrimPrefix(d, "machinedeployments:"+NamespaceFor(project)+"/"))
			}
			return out
		}
		// The later pass first: the fake keeps a deleted object, so both see the same objects.
		if _, err := svc.SyncProvider("r1", project).List(ctx); err != nil {
			t.Fatal(err)
		}
		if got := names(api.deleted); !slices.Equal(got, append([]string{}, c.later...)) {
			t.Errorf("%s: the later pass deleted %v, want %v", c.name, got, c.later)
		}
		api.deleted = nil
		gone, err := svc.PruneMachineDeployments(ctx, project, id)
		if err != nil {
			t.Fatal(err)
		}
		if got := names(api.deleted); !slices.Equal(got, append([]string{}, c.want...)) || !slices.Equal(got, append([]string{}, gone...)) {
			t.Errorf("%s: deleted %v (reported %v), want %v", c.name, got, gone, c.want)
		}
	}
}

// The later pass deletes with the cluster's values as they are when it deletes, not as its own read of the clusters
// found them: a node group edit can cross the pass, and an object that the newer values render must stay.
func TestTheLaterPassDeletesByTheValuesAsTheyAreThen(t *testing.T) {
	const id, project = "pc-c-1", "p1"
	app := func(image string) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": id, "namespace": "argocd", "labels": map[string]any{
				LabelManagedBy: ManagedByValue, LabelService: "svc-1", LabelProject: project}},
			"spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": map[string]any{
				"nodeGroups": []any{map[string]any{"name": "workers", "machineImageId": image, "machineCount": 1}}}}}},
		}
	}
	md := func(node string) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": id + "-workers-" + node, "labels": map[string]any{labelClusterName: id, labelNodeGroup: "workers"}},
			"spec":     map[string]any{"replicas": 1.0}, "status": map[string]any{"readyReplicas": 1.0},
		}
	}
	api := newFakeAPI()
	api.mds = []map[string]any{md("pve1"), md("pve2")}
	// The pass read the group on pve2 alone; an edit has put it back on both nodes since.
	api.apps["argocd/"+id] = app("pve1=9201,pve2=9202")
	NewWithAPI(api, testCfg(), "svc-1").pruneReplaced(context.Background(), project, id, app("pve2=9202"), api.mds)
	if len(api.deleted) != 0 {
		t.Errorf("deleted %v: the values render both objects now", api.deleted)
	}
	api.apps["argocd/"+id] = app("pve2=9202")
	NewWithAPI(api, testCfg(), "svc-1").pruneReplaced(context.Background(), project, id, app("pve2=9202"), api.mds)
	if want := []string{"machinedeployments:" + NamespaceFor(project) + "/" + id + "-workers-pve1"}; !slices.Equal(api.deleted, want) {
		t.Errorf("deleted %v, want %v", api.deleted, want)
	}
	// And the objects are read before the values: an object the sync controller made for newer values after the
	// values were read would not be in them, and would be deleted.
	order := &readOrderAPI{fakeAPI: api}
	if _, err := NewWithAPI(order, testCfg(), "svc-1").PruneMachineDeployments(context.Background(), project, id); err != nil {
		t.Fatal(err)
	}
	if want := []string{"machinedeployments", "application"}; !slices.Equal(order.reads, want) {
		t.Errorf("read %v, want %v", order.reads, want)
	}
}

// readOrderAPI records the order of the two reads of a prune.
type readOrderAPI struct {
	*fakeAPI
	reads []string
}

func (a *readOrderAPI) ListMachineDeployments(ctx context.Context, ns, selector string) ([]map[string]any, error) {
	a.reads = append(a.reads, "machinedeployments")
	return a.fakeAPI.ListMachineDeployments(ctx, ns, selector)
}

func (a *readOrderAPI) GetApplication(ctx context.Context, ns, name string) (map[string]any, error) {
	a.reads = append(a.reads, "application")
	return a.fakeAPI.GetApplication(ctx, ns, name)
}
