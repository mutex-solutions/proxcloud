package platformlife

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// surgePod is a pod that an update starts on a system machine while the one it replaces still runs.
type surgePod struct {
	row           string // the plan row whose move starts it
	milliCPU, miB int64
	rolls         func(PlanChange) bool // nil: every move of the row does
}

// surgePods are the pods of the platform's own updates that need room beside the running ones, with the requests of
// the charts (TestSurgePodsAreTheCharts renders them). On a full system machine such a pod stays Pending and the update
// waits for ever. Not here: a Deployment that may take the old pod away first (Recreate, maxSurge 0, or a maxUnavailable
// that covers its replicas: the stores, the registry, proxmox-csi) and a pod without requests, which fits a full machine.
//
// Known limit: with three voters the Vault's new edge also needs a host without an edge, which is not checked here.
var surgePods = []surgePod{
	{servicesGateway, 110, 80, rollsGateway},
	{FeatureVault, 100, 256, rollsVaultEdge}, // its native edge has the same CPU and less memory
	{FeatureSandbox, 100, 64, rollsSandboxProxy},
	{"images.capmox", 10, 64, nil}, // CAPMOX v0.9.2, infrastructure-components.yaml
}

// The largest CPU and the largest memory of surgePods: what a Vault leaves free on a system machine. CoreDNS, which a new
// Kubernetes version starts anew (100m, 70 MiB), fits in it too.
const (
	updateMilliCPU = 110
	updateMiB      = 256
)

// rollsVaultEdge: 0.5.1 leaves both edges alone and 0.5.2 changes only the public edge
// (TestVaultChartMoveRenders). Assume later moves can also replace the private edge.
func rollsVaultEdge(row PlanChange) bool { return row.From != "0.5.0" || row.To != "0.5.1" }

func vaultNativeChartMove(row PlanChange) bool {
	return row.To == "0.5.2" && (row.From == "0.5.0" || row.From == "0.5.1")
}

func (in *Installation) hasVaultNativeEdge() bool {
	v := in.recordedVault()
	return v != nil && v.Native != nil
}

// roomLeft is what a machine has left (systemRoom), and how much of the need is missing.
func roomLeft(n map[string]any, cpu, memory, needCPU, needMiB int64) string {
	return fmt.Sprintf("%s has %dm and %d MiB (%dm and %d MiB missing)", str(n, "metadata", "name"), max(cpu, 0), max(memory, 0)>>20,
		max(needCPU-cpu, 0), max(needMiB-memory>>20, 0))
}

// updateRoomProblem says why an upgrade with these rows would stop at a new pod that no system machine has room for, else
// empty. Without a system machine that is Ready and takes pods there is nothing to measure, and it says nothing.
func (in *Installation) updateRoomProblem(changes []PlanChange, nodes, pods []map[string]any) string {
	for _, p := range surgePods {
		i := slices.IndexFunc(changes, func(c PlanChange) bool {
			return c.Name == p.row && c.Cluster != ClusterSeed && (c.Class == ClassChart || c.Class == ClassProviderImage) && (p.rolls == nil || p.rolls(c))
		})
		if i < 0 {
			continue
		}
		if p.row == FeatureVault && vaultNativeChartMove(changes[i]) {
			if !in.hasVaultNativeEdge() {
				continue
			}
			p.miB = vaultNativeMiB
		}
		var left []string
		fits := false
		for _, n := range nodes {
			if cpu, memory, ok := systemRoom(n, pods); ok {
				fits = fits || cpu >= p.milliCPU && memory >= p.miB<<20
				left = append(left, roomLeft(n, cpu, memory, p.milliCPU, p.miB))
			}
		}
		if !fits && len(left) > 0 {
			return fmt.Sprintf("The upgrade of %s starts a new pod on a system machine before it stops the old one. The pod requests %dm of CPU and %d MiB of memory, and too little is left: %s. "+
				"Add a system machine or give them more, press Apply this release, then start the upgrade.", p.row, p.milliCPU, p.miB, strings.Join(left, ", "))
		}
	}
	return ""
}

// readUpdateRoom is updateRoomProblem of the platform cluster as it is now. The proxy of a separate sandbox cluster runs on
// that cluster's own system machine.
func (in *Installation) readUpdateRoom(ctx context.Context, wl *kamajik8s.Client, changes []PlanChange) (string, error) {
	if in.Spec.sandboxMode() != SandboxShared {
		changes = slices.DeleteFunc(slices.Clone(changes), func(c PlanChange) bool { return c.Name == FeatureSandbox })
	}
	nodes, err := wl.ListNodes(ctx)
	if err != nil {
		return "", err
	}
	pods, err := wl.ListPodsAllNamespaces(ctx, "")
	if err != nil {
		return "", err
	}
	return in.updateRoomProblem(changes, nodes, pods), nil
}

// roomForUpdates ends the run that begins an upgrade, in stage 1, when a pod of it would find no room: the upgrade has not
// started then, and an apply on the installed release can still change the machines. One that has started is not asked.
func (x *acq) roomForUpdates(ctx context.Context) error {
	if x.from == nil || !x.run.Began {
		return nil
	}
	seed, err := x.seed()
	if err != nil {
		return err
	}
	wl, err := x.workload(ctx, seed)
	if err != nil || wl == nil {
		return err
	}
	why, err := x.in.readUpdateRoom(ctx, wl, x.in.featureRows(Classify(x.from, x.full), x.full))
	if err != nil {
		return classify(CodeWorkloadUnreachable, err)
	}
	if why != "" {
		return permanent(CodeCapacityShort, "%s Nothing was changed.", why)
	}
	return nil
}

var noRoomReason = regexp.MustCompile(`Insufficient [a-z0-9]([a-z0-9./-]*[a-z0-9])?|Too many pods`)

// podUnplaced says that the scheduler finds no machine for the pod, with what the machines lack, else empty. Of the
// scheduler's message only those words are kept: the rest can name taints, volumes and claims.
func podUnplaced(pod map[string]any) string {
	scheduled := cond(pod, "PodScheduled")
	if str(pod, "spec", "nodeName") != "" || str(scheduled, "status") != "False" || str(scheduled, "reason") != "Unschedulable" {
		return ""
	}
	workload := "Pod " + str(pod, "metadata", "namespace") + "/" + str(pod, "metadata", "name")
	if owners, _ := dig(pod, "metadata", "ownerReferences").([]any); len(owners) > 0 {
		owner, _ := owners[0].(map[string]any)
		kind, name := str(owner, "kind"), str(owner, "name")
		if hash := str(pod, "metadata", "labels", "pod-template-hash"); kind == "ReplicaSet" && hash != "" {
			kind, name = "Deployment", strings.TrimSuffix(name, "-"+hash)
		}
		workload = kind + " " + str(pod, "metadata", "namespace") + "/" + name
	}
	lacks := noRoomReason.FindAllString(str(scheduled, "message"), -1)
	slices.Sort(lacks)
	if lacks = slices.Compact(lacks); len(lacks) == 0 {
		return " " + workload + " has a pod that the scheduler finds no machine for."
	}
	why := " " + workload + " has a pod that no machine has room for (" + strings.Join(lacks, ", ") + ")."
	if group := str(pod, "spec", "nodeSelector", GroupLabel); group != "" {
		why += " Add a " + group + " machine or give them more: cancel the run, change the group " + group + " in step 1, save, then Retry. An upgrade that has started takes more machines, not larger ones."
	}
	return why
}
