package platformlife

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Source versions, not release pins. Never infer this capability from a tenant
// chart, the upstream provider version, or a development BOM's pending image.
const (
	localControlPlaneChart = "0.3.5"
	localControlPlaneBuild = 6
	localPlacement         = "local-templates-v1"
)

func (m Machine) hosts() []string {
	if len(m.Nodes) == 0 {
		return []string{m.Node}
	}
	return slices.Clone(m.Nodes)
}

func (m Machine) spread() bool { return len(m.Nodes) > 1 }

func (m Machine) checkHosts() error {
	if len(m.Nodes) == 0 || slices.Equal(m.Nodes, []string{m.Node}) {
		return nil
	}
	if m.Replicas != 3 || len(m.Nodes) != 3 || m.Nodes[0] != m.Node {
		return fmt.Errorf("use three replicas and three distinct nodes starting with controlPlane.node")
	}
	for i, node := range m.Nodes {
		if !nodeRE.MatchString(node) || strings.ToLower(node) != node || slices.Contains(m.Nodes[:i], node) {
			return fmt.Errorf("expected distinct lower-case Proxmox node names, got %q", node)
		}
	}
	return nil
}

func (m Machine) checkTemplates(ids map[string]int) error {
	used := map[int]bool{}
	for _, node := range m.Nodes {
		id := ids[node]
		if id < 100 || id > 999999999 || id == 9999 || used[id] {
			return fmt.Errorf("need distinct local template VMIDs (100 to 999999999 except 9999): %s has %d", node, id)
		}
		used[id] = true
	}
	return nil
}

func controlPlaneCapability(b *BOM) error {
	var chart Chart
	for _, c := range b.Components {
		if c.Cluster == ClusterSeed && c.Name == ClusterName {
			chart = c.Chart
			break
		}
	}
	image, digest, _ := strings.Cut(b.Images.CAPMOX, "@")
	build := capmoxBuild(b)
	if chart.Repo != ownRepo+"charts" || chart.Name != "proxmox-kamaji-cluster" || !sha256Digest.MatchString(chart.Digest) ||
		!versionAtLeast(chart.Version, localControlPlaneChart) || strings.ContainsAny(chart.Version, "-+") ||
		b.CAPI.Seed.Infrastructure != "proxmox:v0.9.2" || !sha256Digest.MatchString(digest) || build < localControlPlaneBuild ||
		image != ownRepo+"proxcloud-capmox:v0.9.2-pc."+strconv.Itoa(build) {
		return fmt.Errorf("controlPlane.nodes requires a BOM with digest-pinned seed cluster chart %s or newer and CAPMOX v0.9.2-pc.%d or newer with %s; leave nodes out on this release", localControlPlaneChart, localControlPlaneBuild, localPlacement)
	}
	return nil
}

// Check the observed placement, not just the count of Running Machines. KCP's
// immutable template carries all the local source IDs, not one VM's templateID.
func (m Machine) placementPending(machines, infra []map[string]any, templates map[string]int) string {
	if !m.spread() {
		return ""
	}
	byName := map[string]map[string]any{}
	for _, pm := range infra {
		byName[str(pm, "metadata", "name")] = pm
	}
	var pins []string
	for _, node := range m.Nodes {
		pins = append(pins, node+"="+strconv.Itoa(templates[node]))
	}
	seen := map[string]bool{}
	for _, machine := range machines {
		if ownerOf(machine) != ClusterName+"-cp" {
			continue
		}
		pm := byName[str(machine, "spec", "infrastructureRef", "name")]
		node := str(pm, "status", "proxmoxNode")
		if !slices.Contains(m.Nodes, node) || seen[node] || templates[node] < 100 ||
			str(pm, "metadata", "annotations", "vm.proxcloud.io/local-node") != node ||
			str(pm, "metadata", "annotations", "vm.proxcloud.io/control-plane-templates") != strings.Join(pins, ",") {
			return fmt.Sprintf("Waiting for a control plane machine on each of %s with its local template; check ProxmoxMachine %s (node %q).", strings.Join(m.Nodes, ", "), str(pm, "metadata", "name"), node)
		}
		seen[node] = true
	}
	if len(seen) != 3 {
		return "Waiting for three distinct control plane nodes."
	}
	return ""
}
