package platformlife

// kamajicpu.go: whether the platform's own control plane and the machines that run customers' control planes have CPU to spare. During an upgrade Cilium
// restarts there and API servers start beside the ones they replace, and what is short then is taken from the API servers
// that serve. And whether they have room for the CPU that the members of etcd request (etcdRoom).

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

const (
	// kamajiBusyPercent is the use of its cores above which a machine is called short. On test sites at about 70 percent
	// customers noticed an upgrade, and on those with time to spare they did not; nothing in between was measured.
	kamajiBusyPercent = 50
	// Warn when the platform API and controllers have less than a fifth of the machine left for bursts.
	controlPlaneBusyPercent = 80
	// The first minutes of a new machine say nothing.
	cpuMinutes = 30
)

type cpuUsage struct {
	all, busy []string
	unread    string
}

// CPU read errors are shown to operators, but an upstream response or URL can contain credentials.
func cpuReadReason(err error) string {
	var api *pve.APIError
	var cert *tls.CertificateVerificationError
	var network net.Error
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	switch {
	case errors.As(err, &api):
		return strings.TrimSpace(fmt.Sprintf("Proxmox returned HTTP %d %s", api.Status, http.StatusText(api.Status)))
	case errors.As(err, &cert):
		return "Proxmox TLS certificate verification failed"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return "Proxmox did not answer in time"
	case errors.Is(err, context.Canceled):
		return "the read was canceled"
	case errors.As(err, &syntax), errors.As(err, &shape):
		return "Proxmox returned an invalid response"
	default:
		return "the connection to Proxmox failed"
	}
}

// Read both groups from one inventory with the CAPI token's VM.Audit. The upgrade plan needs only kamaji.
func readMachineCPU(ctx context.Context, capi *pve.Client, in *Installation, includeControlPlane bool) (kamaji, cp cpuUsage) {
	vms, err := capi.ClusterResources(ctx, "vm")
	if err != nil {
		kamaji.unread = "the VM list (" + cpuReadReason(err) + ")"
		cp.unread = kamaji.unread
		return kamaji, cp
	}
	for _, vm := range vms {
		if vm.Type != "qemu" || vm.Status != "running" || vm.NodeDown || !hasTag(vm.Tags, "pc-platform-"+in.ID) {
			continue
		}
		group, threshold := &kamaji, kamajiBusyPercent
		if includeControlPlane && strings.HasPrefix(vm.Name, ClusterName+"-cp-") {
			group, threshold = &cp, controlPlaneBusyPercent
		} else if !strings.HasPrefix(vm.Name, ClusterName+"-"+groupKamaji+"-") {
			continue
		}
		use, minutes, err := capi.VMCPULastHour(ctx, vm.Node, vm.VMID)
		if err != nil {
			group.unread = fmt.Sprintf("the CPU history of VM %d on %s (%s)", vm.VMID, vm.Node, cpuReadReason(err))
			continue // a missing reading must not hide another busy machine
		}
		if minutes < cpuMinutes {
			continue
		}
		percent := int(use*100 + 0.5)
		text := fmt.Sprintf("%s used %d%% of its %g cores", vm.Name, percent, vm.MaxCPU)
		group.all = append(group.all, text)
		if percent > threshold {
			group.busy = append(group.busy, text)
		}
	}
	for _, g := range []*cpuUsage{&kamaji, &cp} {
		slices.Sort(g.all)
		slices.Sort(g.busy)
	}
	return kamaji, cp
}

// kamajiShort says what busy machines mean for an upgrade and what to do.
func kamajiShort(busy []string) string {
	return fmt.Sprintf("The machines of the group kamaji have too little CPU for the customers' clusters on them: in the last hour %s. Above %d%% an upgrade can take the API of clusters there away: "+
		"on test sites at about 70%% requests failed for up to 79 seconds. Before the upgrade give the group more machines (a higher minimum when it autoscales) or more cores in step 1, save, and press Apply this release. "+
		"More cores replace the machines that run. A new machine takes API servers over only when they are replaced, as the platform update of a cluster does.",
		strings.Join(busy, "; "), kamajiBusyPercent)
}

// cpuChecks only warns. A group with too little history has no row.
func cpuChecks(ctx context.Context, capi *pve.Client, in *Installation) []Check {
	if capi == nil {
		return nil
	}
	kamaji, cp := readMachineCPU(ctx, capi, in, true)
	var out []Check
	switch {
	case len(cp.busy) > 0:
		msg := fmt.Sprintf("The platform control plane is short of CPU: in the last hour %s. Above %d%% the API and controllers may stop responding. "+
			"Finish any upgrade first. In step 1 give the control plane more cores (at least 4 cores per machine), save, then press Apply this release. "+
			"This replaces the machines one at a time and needs room for one extra machine. With one machine, expect about a minute without the platform API.",
			strings.Join(cp.busy, "; "), controlPlaneBusyPercent)
		out = append(out, Check{ID: "control-plane-cpu", Status: CheckWarn, Message: msg})
	case cp.unread != "":
		out = append(out, Check{ID: "control-plane-cpu", Status: CheckWarn, Message: "The platform control plane's CPU use is not known. Could not read " + cp.unread + " with " + pve.CAPITokenID + "."})
	case len(cp.all) > 0:
		out = append(out, Check{ID: "control-plane-cpu", Status: CheckOK, Message: "Platform control plane in the last hour: " + strings.Join(cp.all, "; ") + "."})
	}
	switch {
	case len(kamaji.busy) > 0:
		out = append(out, Check{ID: "kamaji-cpu", Status: CheckWarn, Message: kamajiShort(kamaji.busy)})
	case kamaji.unread != "":
		out = append(out, Check{ID: "kamaji-cpu", Status: CheckWarn, Message: "Could not read " + kamaji.unread + " with " + pve.CAPITokenID + ", so whether the kamaji machines have enough CPU for an upgrade is not known."})
	case len(kamaji.all) > 0:
		out = append(out, Check{ID: "kamaji-cpu", Status: CheckOK, Message: "The machines of the group kamaji have CPU to spare: in the last hour " + strings.Join(kamaji.all, "; ") + "."})
	}
	return out
}

// NeedKamajiCPU says on the line of the Kubernetes clusters, for each move of p that has not started and restarts
// something on the platform cluster, that the kamaji machines are short of CPU: the line is about machines with time to spare. It blocks
// nothing. After every other Need: those write the effects again.
func (p *Plan) NeedKamajiCPU(ctx context.Context, in *Installation, capi *pve.Client) {
	if capi == nil {
		return
	}
	var moves []*Upgrade
	for _, u := range []*Upgrade{p.Upgrade, p.Replacement} {
		if u != nil && !u.InProgress && len(u.Effects) > 0 &&
			slices.ContainsFunc(u.Changes, func(c PlanChange) bool {
				return c.Cluster != ClusterSeed && c.Class == ClassChart && !restartsStores(c.Name) &&
					(c.Name != evictRow || slices.Contains(strings.Split(c.To, ", "), "kamaji"))
			}) {
			moves = append(moves, u)
		}
	}
	if len(moves) == 0 {
		return
	}
	if usage, _ := readMachineCPU(ctx, capi, in, false); len(usage.busy) > 0 { // the Check says what could not be read
		for _, u := range moves {
			u.Effects[0].Interrupts = true
			u.Effects[0].What += " That holds while the platform has CPU to spare, and now it does not. " + kamajiShort(usage.busy)
		}
	}
}

// hasTag reports that a VM's tags, as Proxmox lists them, name tag.
func hasTag(tags, tag string) bool {
	return slices.Contains(strings.FieldsFunc(tags, func(c rune) bool { return c == ';' || c == ',' || c == ' ' }), tag)
}

// etcdMemberRequests is the CPU and the memory b's render requests for a member of a store of so many (etcdValues).
func etcdMemberRequests(b *BOM, members int) (cpu, memory int64) {
	v, _ := etcdValues(RenderEtcd{Members: max(members, 1), CPU: kamaji.ChartHasControlPlaneCPU(b.TenantCharts.Kubernetes.Version)})
	cpu, _ = sandbox.ParseCPUMilli(dig(v, "resources", "requests", "cpu"))
	memory, _ = sandbox.ParseMemBytes(dig(v, "resources", "requests", "memory"))
	return cpu, memory
}

// etcdRoom is why a member of etcd that joins, or is replaced for a larger request, would find no machine that takes it ("":
// each finds one, or none asks for more). A pod that finds none stays Pending, and with one member every tenant API server is
// away for that long. joins are the members the store does not have yet, in the order they come, and ordinals those that run, in
// the order they are replaced after that: the one before holds its room already. Counted
// is what the pods of a machine request, not what they use, as the scheduler does; one that is on its way out still counts. A member
// that has no machine now is passed over: it is down already, and to refuse helps nobody.
func etcdRoom(ctx context.Context, wl *kamajik8s.Client, b *BOM, ns string, members int, joins, ordinals []int) (string, error) {
	needCPU, needMemory := etcdMemberRequests(b, members)
	if needCPU == 0 {
		return "", nil
	}
	pods, err := wl.ListPodsAllNamespaces(ctx, "")
	if err != nil {
		return "", err
	}
	type room struct{ cpu, memory int64 }
	taken := map[string]room{}
	member := map[int]map[string]any{}
	holds := map[string]int{} // the members on a machine
	for _, p := range pods {
		if phase := str(p, "status", "phase"); phase == "Succeeded" || phase == "Failed" {
			continue
		}
		node := str(p, "spec", "nodeName")
		cpu, memory := sandbox.PodRequests(p)
		taken[node] = room{taken[node].cpu + cpu, taken[node].memory + memory}
		for i := range etcdThree {
			if node == "" || str(p, "metadata", "namespace") != ns || str(p, "metadata", "name") != etcdPod(i) {
				continue
			}
			if holds[node]++; slices.Contains(ordinals, i) && (cpu < needCPU || memory < needMemory) {
				member[i] = p
			}
		}
	}
	if len(member)+len(joins) == 0 {
		return "", nil
	}
	nodes, err := wl.ListNodes(ctx)
	if err != nil {
		return "", err
	}
	free, machine := map[string]room{}, map[string]map[string]any{}
	for _, n := range nodes {
		name := str(n, "metadata", "name")
		machine[name] = n
		cpu, okCPU := sandbox.ParseCPUMilli(dig(n, "status", "allocatable", "cpu"))
		memory, okMemory := sandbox.ParseMemBytes(dig(n, "status", "allocatable", "memory"))
		if okCPU && okMemory && takesKamaji(n) {
			free[name] = room{cpu - taken[name].cpu, memory - taken[name].memory}
		}
	}
	since, beside := " from this release on", ""
	if len(joins) > 0 {
		since, beside = "", " when the members before it run"
	}
	for n, i := range slices.Concat(joins, ordinals) {
		p := member[i]
		if p == nil && n >= len(joins) {
			continue
		}
		own := str(p, "spec", "nodeName") // "" of a member that joins
		if f, ok := free[own]; ok {
			// Its pod goes first.
			cpu, memory := sandbox.PodRequests(p)
			free[own] = room{f.cpu + cpu, f.memory + memory}
			holds[own]--
		}
		volume, err := claimVolume(ctx, wl, ns, "data-"+etcdPod(i))
		if err != nil {
			return "", err
		}
		at, left := "", []string{}
		// Its own machine first: there it takes no memory from others. Then as the scheduler prefers: the fewest members
		// (etcdValues), the most room.
		names := slices.SortedFunc(maps.Keys(free), func(a, b string) int {
			return cmp.Or(cmp.Compare(holds[a], holds[b]), cmp.Compare(free[b].cpu, free[a].cpu), cmp.Compare(a, b))
		})
		names = slices.DeleteFunc(names, func(name string) bool { return name == own })
		for _, name := range append([]string{own}, names...) {
			f, ok := free[name]
			if !ok || !volumeReaches(volume, machine[name]) {
				continue
			}
			if f.cpu >= needCPU && f.memory >= needMemory {
				at = name
				break
			}
			left = append(left, fmt.Sprintf("%s has %dm and %d MiB", name, max(f.cpu, 0), max(f.memory, 0)>>20))
		}
		if at != "" {
			free[at] = room{free[at].cpu - needCPU, free[at].memory - needMemory}
			holds[at]++
			continue
		}
		where := "no machine of the group kamaji that is Ready takes pods and can hold its volume"
		if len(left) > 0 {
			where = "of the machines that can hold its volume " + strings.Join(left, ", ") + " left that no pod requests" + beside
		}
		on := ""
		if zone := str(machine[own], "metadata", "labels", "topology.kubernetes.io/zone"); zone != "" && dig(volume, "spec", "nodeAffinity") != nil {
			on = " on the Proxmox node " + zone
		}
		size := fmt.Sprintf("%dm of CPU", needCPU)
		if needMemory > 0 {
			size += fmt.Sprintf(" and %d MiB of memory", needMemory>>20)
		}
		again := ""
		if p != nil {
			again = " again"
		}
		return fmt.Sprintf("%s requests %s%s, and %s. It would not start%s. Add a machine to the group%s (a higher minimum when it autoscales).",
			etcdPod(i), size, since, where, again, on), nil
	}
	return "", nil
}

// addsKamaji: the settings ask for more machines of the group kamaji than there are.
func (in *Installation) addsKamaji(ctx context.Context, wl *kamajik8s.Client) (bool, error) {
	nodes, err := wl.ListNodes(ctx)
	have := 0
	for _, n := range nodes {
		if str(n, "metadata", "labels", GroupLabel) == groupKamaji {
			have++
		}
	}
	return slices.ContainsFunc(in.Spec.platformCluster().NodeGroups, func(g NodeGroup) bool { return g.Name == groupKamaji && g.floor() > have }), err
}

// takesKamaji: the scheduler can put a pod of the group kamaji on node n.
func takesKamaji(n map[string]any) bool {
	taints, _ := dig(n, "spec", "taints").([]any)
	return str(n, "metadata", "labels", GroupLabel) == groupKamaji && condition(n, "Ready") == "True" && dig(n, "spec", "unschedulable") != true &&
		!slices.ContainsFunc(taints, func(t any) bool { return dig(t, "effect") != "PreferNoSchedule" && dig(t, "key") != GroupTaintKey })
}

// claimVolume is the volume of claim ns/name, nil while it has none.
func claimVolume(ctx context.Context, wl *kamajik8s.Client, ns, name string) (map[string]any, error) {
	claim, err := wl.GetCore(ctx, "persistentvolumeclaims", ns, name)
	if err != nil || str(claim, "spec", "volumeName") == "" {
		return nil, err
	}
	return wl.GetClusterScoped(ctx, "", "v1", "persistentvolumes", str(claim, "spec", "volumeName"))
}
