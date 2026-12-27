package project

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func gpuPlacement(name string, count, cards int, image string) kamaji.GroupPlacement {
	g := placeGroup(name, count, image, nil)
	g.GPUs = kamaji.MachineGPUs{Mapping: "k8s-a", Count: cards, Model: "nvidia-3090"}
	return g
}

// Every worker that is asked for and has no VM holds its cards, the maximum of an autoscaled group included, and one that
// has a VM is counted by that.
func TestKamajiPendingWorkersHoldTheirCards(t *testing.T) {
	group := func(name string, more map[string]any) map[string]any {
		g := map[string]any{"name": name, "machineCount": 1.0, "machineCores": 2.0, "machineMemoryMiB": 4096.0, "machineImageId": "pve1=9201,pve2=9202",
			"machineRootVolume": map[string]any{"diskSize": 40.0}, "machineGPUs": map[string]any{"mapping": "k8s-a", "count": 2.0, "model": "nvidia-3090", "taint": true}}
		maps.Copy(g, more)
		return g
	}
	clusters := []kamaji.ClusterValues{{ID: "pc-c-a", Values: map[string]any{"proxmox": map[string]any{"region": "az1"}, "nodeGroups": []any{
		group("fixed", map[string]any{"machineCount": 2.0, "machinePlacement": map[string]any{"pve1": 1.0, "pve2": 1.0}}),
		group("auto", map[string]any{"autoscale": true, "machineCountMin": 1.0, "machineCountMax": 2.0, "machinePlacement": map[string]any{"pve2": 1.0}, "machinePlacementMax": map[string]any{"pve2": 2.0}}),
	}}}}
	vms := []pve.ClusterResource{{Type: "qemu", VMID: 101, Node: "pve1", Name: "pc-c-a-fixed-pve1-x-y", Tags: "pc-k8s-pc-c-a"}}
	held := func(clusters []kamaji.ClusterValues, vms []pve.ClusterResource, cards int) map[string]int {
		out := map[string]int{}
		for _, c := range kamajiPendingGPUs(clusters, "az1")(vms, func(vmid int, mapping string) int {
			if vmid != 101 || mapping != "k8s-a" {
				t.Errorf("asked for %s of VM %d", mapping, vmid)
			}
			return cards
		}) {
			if !strings.Contains(c.Name, "pc-c-a") || slices.ContainsFunc(c.MappingIDs, func(id string) bool { return id != "k8s-a" }) {
				t.Errorf("%+v", c)
			}
			out[c.Node] += len(c.MappingIDs)
		}
		return out
	}
	if got := held(clusters, vms, 2); !maps.Equal(got, map[string]int{"pve2": 6}) {
		t.Errorf("held %v, want 6 on pve2: one worker of fixed and two of auto", got)
	}
	// Its VM is there and has no cards yet, or not all: they are still to come, or they would be in neither count.
	for cards := range 2 {
		if got := held(clusters, vms, cards); !maps.Equal(got, map[string]int{"pve1": 2, "pve2": 6}) {
			t.Errorf("held %v beside a VM with %d of its 2 cards", got, cards)
		}
	}
	// A group that has left the values holds what its MachineDeployments still ask for.
	left := []kamaji.ClusterValues{{ID: "pc-c-a", Values: map[string]any{"proxmox": map[string]any{"region": "az1"}}, Live: map[string]map[string]int{"fixed": {"pve1": 3}},
		LiveGPUs: map[string]kamaji.MachineGPUs{"fixed": {Mapping: "k8s-a", Count: 2, Model: "nvidia-3090"}}}}
	if got := held(left, vms, 2); !maps.Equal(got, map[string]int{"pve1": 4}) {
		t.Errorf("held %v for a removed group of three with one VM, want 4 on pve1", got)
	}
}

// The free cards of a node are shared by the groups of one request, are read only for a group that needs one, and a group
// that stays where it is needs none.
func TestKamajiPlaceGPUGroups(t *testing.T) {
	const both = "pve1=9201,pve2=9202"
	site := func(free map[string]int) (*kamajiCapacity, *int) {
		c, reads := placeSite(64, 64), 0
		c.readCards = func() (map[string]map[string]int, *httpx.HTTPError) {
			reads++
			return map[string]map[string]int{"k8s-a": free}, nil
		}
		return c, &reads
	}
	place := func(c *kamajiCapacity, prev, next []kamaji.GroupPlacement) ([]map[string]int, *httpx.HTTPError) {
		return kamajiPlaceGroups(prev, next, func() (*kamajiCapacity, *httpx.HTTPError) { return c, nil }, nil, nil)
	}
	c, reads := site(map[string]int{"pve1": 2, "pve2": 1})
	got, herr := place(c, nil, []kamaji.GroupPlacement{placeGroup("plain", 2, both, nil), gpuPlacement("a", 2, 1, both), gpuPlacement("b", 1, 1, both)})
	if herr != nil || got[1]["pve1"]+got[2]["pve1"] != 2 || got[1]["pve2"]+got[2]["pve2"] != 1 || *reads != 1 {
		t.Errorf("three cards for two groups: %v %v, %d reads", got, herr, *reads)
	}
	c, _ = site(map[string]int{"pve1": 2, "pve2": 1, "pve3": 9})
	if _, herr := place(c, nil, []kamaji.GroupPlacement{gpuPlacement("a", 2, 1, both), gpuPlacement("b", 2, 1, both)}); herr == nil ||
		!strings.Contains(herr.Msg, `Node group "b": only 1 of 2 new workers can get their GPUs (1 x nvidia-3090`) {
		t.Errorf("one card too few, and nine on a node without the image: %v", herr)
	}
	// Cards enough and no memory is another refusal.
	c, _ = site(map[string]int{"pve1": 9})
	big := gpuPlacement("a", 1, 1, both)
	big.MemoryMiB = 128 << 10
	if _, herr := place(c, nil, []kamaji.GroupPlacement{big}); herr == nil || !strings.Contains(herr.Msg, "only 0 of 1 new workers fit (flavor small") {
		t.Errorf("no memory: %v", herr)
	}
	// All cards in use: the group that has them, and the plain one beside it, are placed without a look at them.
	c, reads = site(nil)
	c.readCards = func() (map[string]map[string]int, *httpx.HTTPError) { *reads++; return nil, errPVEUnavailable }
	runs := []kamaji.GroupPlacement{gpuPlacement("a", 3, 1, both), placeGroup("plain", 1, both, nil)}
	if got, herr := place(c, runs, []kamaji.GroupPlacement{gpuPlacement("a", 2, 1, "pve1=9301,pve2=9302"), placeGroup("plain", 3, both, nil)}); herr != nil || got[0]["pve1"]+got[0]["pve2"] != 2 || *reads != 0 {
		t.Errorf("fewer GPU workers on a new image, more plain ones: %v %v, %d reads", got, herr, *reads)
	}
	if _, herr := place(c, runs, []kamaji.GroupPlacement{gpuPlacement("a", 4, 1, both)}); herr != errPVEUnavailable {
		t.Errorf("one more while the cards cannot be read: %v", herr)
	}

	// All workers on one Proxmox node: the one with the cards for all, and a node that was tried takes none away.
	c, _ = site(map[string]int{"pve1": 1, "pve2": 2})
	if herr := c.pickOnly([]kamaji.GroupPlacement{placeGroup("plain", 1, both, nil), gpuPlacement("a", 2, 1, both)}); herr != nil || c.only != "pve2" || c.cards["k8s-a"]["pve1"] != 1 || c.cards["k8s-a"]["pve2"] != 2 {
		t.Errorf("only %q, cards %v: %v", c.only, c.cards, herr)
	}
	if herr := c.pickOnly([]kamaji.GroupPlacement{gpuPlacement("a", 3, 1, both)}); herr == nil {
		t.Error("three cards on a node that has two")
	}
}

// A GPU group whose disk grows keeps the room for its maximum: with every card its own there is nothing free to place it anew.
func TestKamajiGPUGroupWithALargerDiskKeepsItsCards(t *testing.T) {
	auto := func(disk int) kamaji.GroupPlacement {
		g := gpuPlacement("a", 1, 1, "pve1=9201,pve2=9202")
		g.Autoscale, g.Max, g.DiskGiB, g.Placement, g.PlacementMax = true, 3, disk, map[string]int{"pve1": 1}, map[string]int{"pve1": 2, "pve2": 1}
		return g
	}
	rendered := []any{map[string]any{"name": "a", "machineFlavor": "g1", "machineImageId": "pve1=9201,pve2=9202", "machineCount": 1, "autoscale": true, "machineCountMin": 1, "machineCountMax": 3,
		"machineCores": 2, "machineMemoryMiB": 8192, "machineRootVolume": map[string]any{"diskSize": 80}, "machineGPUs": map[string]any{"mapping": "k8s-a", "count": 1, "model": "nvidia-3090", "taint": true}}}
	live := func() (now, most, unready map[string]map[string]int, err error) {
		return map[string]map[string]int{"a": {"pve1": 1, "pve2": 0}}, map[string]map[string]int{"a": {"pve1": 2, "pve2": 1}}, nil, nil
	}
	full := func() (*kamajiCapacity, *httpx.HTTPError) {
		c := placeSite(64, 64)
		c.cards = map[string]map[string]int{"k8s-a": {"pve1": 0, "pve2": 0}}
		return c, nil
	}
	if err := kamajiApplyPlacement([]kamaji.GroupPlacement{auto(40)}, rendered, full, nil, nil, live, nil, nil); err != nil {
		t.Fatal(err)
	}
	if g := kamaji.GroupPlacements(map[string]any{"nodeGroups": rendered})[0]; !maps.Equal(g.PlacementMax, map[string]int{"pve1": 2, "pve2": 1}) {
		t.Errorf("shares %v", g.PlacementMax)
	}
}
