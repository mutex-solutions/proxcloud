package pve

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
)

// kubeP40s names the Kubernetes mappings; p40s names those of servers.
func kubeP40s(id string) string {
	if strings.HasPrefix(id, "k8s-p40") || id == "pool" {
		return "p40"
	}
	return ""
}

// scanned is a map entry as gpu-scan.py leaves it in a mapping for Kubernetes nodes.
func scanned(node, path, group string) string {
	at := strings.Join(pciAddrs(path), "/")
	return entry(node, path, group) + ",description=proxcloud socket=0 at=pci0000:15/" + at + " peers=none"
}

func readPools(t *testing.T, site *gpuSite, holds func(context.Context) ([]GPUHold, error), promises ...func(context.Context) (GPUPending, error)) map[string]GPUPool {
	t.Helper()
	pools, err := site.service(t).GPUPools(context.Background(), kubeP40s, holds, append(promises, nil)[0])
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]GPUPool{}
	for _, p := range pools {
		out[p.Node+" "+p.MappingID] = p
	}
	return out
}

// Proxmox picks the entry, so one bad entry takes the node out and nothing else.
func TestGPUPoolsOfferNothingBesideABadEntry(t *testing.T) {
	one, two := scanned("n1", "0000:16:00.0", "1"), scanned("n1", "0000:17:00.0", "2")
	refused := func(word string) string { return strings.Replace(two, " at=", " refused="+word+" at=", 1) }
	for name, tt := range map[string]struct {
		n1    []string
		other map[string][]string
		vms   map[string][]string
		fault string // "" = the node offers its two cards
	}{
		"sound":                    {[]string{one, two}, nil, nil, ""},
		"the same address on n2":   {[]string{one, two}, map[string][]string{"gpu1": {entry("n2", "0000:17:00.0", "9")}}, nil, ""},
		"held by the mapping once": {[]string{one, refused("held-by-name")}, nil, nil, ""},
		"not scanned":              {[]string{one, entry("n1", "0000:17:00.0", "2")}, nil, nil, "0000:17:00.0: Not scanned"},
		"scanned before v0.19":     {[]string{one, strings.TrimSuffix(two, " peers=none")}, nil, nil, "0000:17:00.0: Not scanned"},
		"a GPU without a mapping":  {[]string{one, strings.Replace(two, "peers=none", "peers=0000:18:00.0;0000:19:00.0", 1)}, nil, nil, "0000:17:00.0: It is in one IOMMU group with 0000:19:00.0"},
		"an address twice":         {[]string{one, scanned("n1", "0000:16:00", "1")}, nil, nil, "0000:16:00.0: Two entries name it"},
		"two in one group":         {[]string{one, scanned("n1", "0000:17:00.0", "1")}, nil, nil, "0000:16:00.0: It is in one IOMMU group with 0000:17:00.0"},
		"a server's card":          {[]string{one, two}, map[string][]string{"gpu1": {entry("n1", "0000:17:00", "2")}}, nil, "0000:17:00.0: Mapping gpu1 names it too"},
		"a group of a server card": {[]string{one, two}, map[string][]string{"gpu1": {entry("n1", "0000:18:00.0", "2")}}, nil, "0000:17:00.0: Mapping gpu1 has a device of the same IOMMU group"},
		"a mapping outside gpus":   {[]string{one, two}, map[string][]string{"nic": {entry("n1", "0000:16:00.1", "1")}}, nil, "Mapping nic"},
		"refused by the scan":      {[]string{one, refused("held-by-vm")}, nil, nil, "0000:17:00.0: A VM that ProxCloud did not make uses it"},
		"no IOMMU group":           {[]string{one, scanned("n1", "0000:17:00.0", "-1")}, nil, nil, "0000:17:00.0: The entry names no IOMMU group"},
		"an entry of two devices":  {[]string{one, entry("n1", "0000:17:00.0;0000:17:00.1", "2")}, nil, nil, "0000:17:00.0 0000:17:00.1: One entry names several devices"},
		"no address":               {[]string{one, two, entry("n1", "", "3")}, nil, nil, "An entry: It has no PCI address"},
		"a card before Turing":     {[]string{one, strings.Replace(two, "10de:2204", "10de:1b38", 1)}, nil, nil, "0000:17:00.0: The driver image does not support this card"},
		"held by its address":      {[]string{one, two}, nil, map[string][]string{"n1/101": {"0000:17:00,pcie=1"}}, "0000:17:00.0: VM 101 has it by its PCI address"},
	} {
		site := &gpuSite{maps: map[string][]string{"k8s-p40": append(slices.Clone(tt.n1), scanned("n2", "0000:16:00.0", "1"))}, vms: tt.vms}
		for id, entries := range tt.other {
			site.maps[id] = entries
		}
		pools := readPools(t, site, nil)
		n1, n2 := pools["n1 k8s-p40"], pools["n2 k8s-p40"]
		if faults := strings.Join(n1.Faults, "|"); (tt.fault == "") != (faults == "") || !strings.Contains(faults, tt.fault) {
			t.Errorf("%s: faults %q, want %q", name, faults, tt.fault)
		}
		if want := map[bool]int{true: 2, false: 0}[tt.fault == ""]; n1.Free() != want {
			t.Errorf("%s: n1 offers %d cards, want %d", name, n1.Free(), want)
		}
		if n2.Free() != 1 || len(n2.Faults) != 0 {
			t.Errorf("%s: n2 offers %d cards, want its 1: %q", name, n2.Free(), n2.Faults)
		}
	}
	// A card that moved, or is gone: Proxmox checks every entry before it picks one.
	site := &gpuSite{maps: map[string][]string{"k8s-p40": {one, two, scanned("n2", "0000:16:00.0", "1"), scanned("n3", "0000:16:00.0", "1"), scanned("n4", "0000:16:00.0", "1")}},
		wrong: map[string]string{"n1": "Invalid configuration: PCI device '0000:17:00.0' not found\n", "n3": "595", "n4": "gone"}}
	moved := readPools(t, site, nil)
	if p := moved["n1 k8s-p40"]; p.Free() != 0 || !strings.Contains(strings.Join(p.Faults, "|"), "'0000:17:00.0' not found. Correct") {
		t.Errorf("a card that is gone: %+v", p)
	}
	if p := moved["n3 k8s-p40"]; p.Free() != 0 || !p.NodeDown {
		t.Errorf("a node that does not check its entries: %+v", p)
	}
	// Taken out of Proxmox after it was listed: a node that finds no problem with it has not looked at it.
	if p := moved["n4 k8s-p40"]; p.Free() != 0 || !strings.Contains(strings.Join(p.Faults, "|"), "Proxmox does not have it any more") {
		t.Errorf("a mapping that is gone: %+v", p)
	}
	if p := moved["n2 k8s-p40"]; p.Free() != 1 {
		t.Errorf("a node whose entries fit: %+v", p)
	}
	// The caller leaves in the middle: an error, and not nodes that do not answer, which would be kept as the answer.
	ctx, leave := context.WithCancel(context.Background())
	site.asked = leave
	if pools, err := site.service(t).GPUPools(ctx, kubeP40s, nil, nil); err == nil {
		t.Errorf("a caller that left got %+v", pools)
	}
	// The mapping itself: an id that the scan does not know, and a second mapping of the model.
	pools := readPools(t, &gpuSite{maps: map[string][]string{"k8s-p40": {one}, "pool": {two}, "k8s-p40-b": {scanned("n1", "0000:18:00.0", "3")}}}, nil)
	if p := pools["n1 pool"]; p.Free() != 0 || !strings.Contains(strings.Join(p.Faults, "|"), "begins with k8s-") {
		t.Errorf("an id without the prefix: %+v", p)
	}
	if p := pools["n1 k8s-p40-b"]; p.Free() != 0 || !strings.Contains(strings.Join(p.Faults, "|"), "from k8s-p40.") {
		t.Errorf("a second mapping of one model: %+v", p)
	}
	if p := pools["n1 k8s-p40"]; p.Free() != 1 || len(p.Problems()) != 0 {
		t.Errorf("the first mapping of the model: %+v", p)
	}
}

// Every VM that names the mapping has one card of it for each time, whoever made the VM, on its own node.
func TestGPUPoolsCount(t *testing.T) {
	site := &gpuSite{
		maps: map[string][]string{"k8s-p40": {
			scanned("n1", "0000:16:00.0", "1"), scanned("n1", "0000:17:00.0", "2"), scanned("n1", "0000:18:00.0", "3"), scanned("n1", "0000:19:00.0", "4"), scanned("n1", "0000:1a:00.0", "5"), scanned("n1", "0000:1b:00.0", "6"),
			scanned("n2", "0000:16:00.0", "1"), scanned("n2", "0000:17:00.0", "2"), scanned("n3", "0000:16:00.0", "1")}},
		vms: map[string][]string{
			"n1/101": {"mapping=k8s-p40,pcie=1", "mapping=k8s-p40,pcie=1"}, "n1/900": {"mapping=k8s-p40"}, "n1/102": {},
			"n2/103": {"mapping=nic"}, "n3/104": nil,
		},
	}
	holds := func(context.Context) ([]GPUHold, error) {
		if len(site.reads) != 0 {
			t.Error("the holds were read after the VMs")
		}
		// 101 is being restored and its config names its cards again: it has two, not four.
		return []GPUHold{{Node: "n1", MappingIDs: []string{"k8s-p40"}}, {Node: "n1", MappingIDs: []string{"k8s-p40", "k8s-p40"}, VMID: 101, AtWork: true}}, nil
	}
	promises := func(context.Context) (GPUPending, error) {
		if len(site.reads) != 0 {
			t.Error("what the clusters are to have was read after the VMs")
		}
		return func(vms []ClusterResource, has func(int, string) int) []GPUHold {
			if len(vms) != len(site.vms) || has(101, "k8s-p40") != 2 || has(900, "k8s-p40") != 1 || has(102, "k8s-p40") != 0 || has(103, "k8s-p40") != 0 || has(7, "k8s-p40") != 0 {
				t.Errorf("%d VMs; 101 has %d cards, 900 %d, 102 %d", len(vms), has(101, "k8s-p40"), has(900, "k8s-p40"), has(102, "k8s-p40"))
			}
			return []GPUHold{{Node: "n1", MappingIDs: []string{"k8s-p40"}, Name: "a node to come"}}
		}, nil
	}
	pools := readPools(t, site, holds, promises)
	n1, n2, n3 := pools["n1 k8s-p40"], pools["n2 k8s-p40"], pools["n3 k8s-p40"]
	if len(n1.Cards) != 6 || len(n1.Holders) != 5 || n1.Free() != 1 {
		t.Errorf("n1: %+v", n1)
	}
	for _, name := range []string{"a server being built", "a node to come"} {
		if !slices.ContainsFunc(n1.Holders, func(h GPUHolder) bool { return h.VMID == 0 && h.Name == name }) {
			t.Errorf("%s holds a card without a VM: %+v", name, n1.Holders)
		}
	}
	if n2.Free() != 2 {
		t.Errorf("n2: %+v", n2)
	}
	if free := (GPUPools{n1, n2, n3}).Free(); len(free) != 1 || !maps.Equal(free["k8s-p40"], map[string]int{"n1": 1, "n2": 2, "n3": 0}) {
		t.Errorf("free per node: %v", free)
	}
	// New nodes get the first of two mappings of a model, as the pools count it, and none of a model without one.
	site.maps["k8s-p40-b"] = site.maps["k8s-p40"][:1]
	for alias, want := range map[string]string{"p40": "k8s-p40", "other": ""} {
		if id, err := site.service(t).KubernetesGPUMapping(context.Background(), alias, kubeP40s); err != nil || id != want {
			t.Errorf("the mapping of %s is %q (%v), want %q", alias, id, err, want)
		}
	}
	delete(site.maps, "k8s-p40-b")
	if !n3.NodeDown || n3.Free() != 0 || !strings.Contains(strings.Join(n3.Problems(), "|"), "does not answer") {
		t.Errorf("n3 does not answer: %+v", n3)
	}
	if slices.Contains(site.reads, "check n3") {
		t.Error("a node that does not answer was asked again")
	}
	if total, free, perNode := (GPUPools{n1, n2, n3}).Count("p40"); total != 9 || free != 3 || perNode != 2 {
		t.Errorf("%d cards, %d free, %d for one node", total, free, perNode)
	}
	if total, _, _ := (GPUPools{n1}).Count("other"); total != 0 {
		t.Errorf("%d cards of a model without a mapping", total)
	}
	// Two cards, and a change that waits for the stop takes one away: both are still taken.
	p := GPUPool{MappingID: "k8s-p40", Cards: []string{"a", "b", "c"}}
	dev := hostPCIDev{mapping: "k8s-p40"}
	p.take(gpuUse{devs: []hostPCIDev{dev, dev}, by: GPUHolder{VMID: 7, UntilStop: true}})
	p.take(gpuUse{devs: []hostPCIDev{dev}, by: GPUHolder{VMID: 7}})
	if p.Free() != 1 || p.Holders[0].UntilStop || !p.Holders[1].UntilStop {
		t.Errorf("%+v", p)
	}
	// A site without such a mapping: the VMs are not asked.
	site.maps, site.reads = map[string][]string{"gpu1": {entry("n1", "0000:16:00.0", "1")}}, nil
	if pools := readPools(t, site, nil); len(pools) != 0 || len(site.reads) != 0 {
		t.Errorf("%v, %d reads", pools, len(site.reads))
	}
}

// One card in both kinds of mapping, or two cards of one IOMMU group: whichever comes first, the other side gets none.
func TestGPUPoolsAndServersNeverShareACard(t *testing.T) {
	for name, servers := range map[string]string{"one card": entry("n1", "0000:16:00.0", "1"), "one group": entry("n1", "0000:20:00.0", "1")} {
		for vm, tt := range map[string]struct {
			has     []string
			gpuFree bool
		}{"nobody": {nil, true}, "the server first": {[]string{"mapping=gpu1"}, false}, "the node first": {[]string{"mapping=k8s-p40"}, false}} {
			site := &gpuSite{maps: map[string][]string{
				"gpu1": {servers}, "gpu2": {entry("n1", "0000:21:00.0", "7")},
				"k8s-p40": {scanned("n1", "0000:16:00.0", "1"), scanned("n1", "0000:17:00.0", "2"), scanned("n2", "0000:16:00.0", "1")},
			}, vms: map[string][]string{}}
			if tt.has != nil {
				site.vms["n1/101"] = tt.has
			}
			cards, err := site.service(t).GPUCards(context.Background(), "p40", p40s, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"n1 gpu1", "n1 gpu2"}
			if !tt.gpuFree {
				want[0] += " taken"
			}
			if got := summary(cards); !slices.Equal(got, want) {
				t.Errorf("%s, %s: servers see %q, want %q", name, vm, got, want)
			}
			pools := readPools(t, site, nil)
			if n1, n2 := pools["n1 k8s-p40"], pools["n2 k8s-p40"]; n1.Free() != 0 || n2.Free() != 1 {
				t.Errorf("%s, %s: n1 offers %d and n2 %d, want 0 and 1", name, vm, n1.Free(), n2.Free())
			}
		}
	}
}

// A VM made by hand has the only card of the mapping, and the scan ran meanwhile. The card is free again as soon as the VM
// lets go of it, without a second scan. In a mapping that is not marked, whatever its id, it stays refused to servers: the
// portal may not see the VM.
func TestGPUPoolsHolderComesAndGoes(t *testing.T) {
	site := &gpuSite{maps: map[string][]string{"k8s-p40": {strings.Replace(scanned("n1", "0000:16:00.0", "1"), " at=", " refused=held-by-name at=", 1)}},
		vms: map[string][]string{"n1/900": {"mapping=k8s-p40"}}}
	if p := readPools(t, site, nil)["n1 k8s-p40"]; p.Free() != 0 || len(p.Holders) != 1 || len(p.Faults) != 0 {
		t.Errorf("while the VM has it: %+v", p)
	}
	site.vms["n1/900"] = []string{}
	if p := readPools(t, site, nil)["n1 k8s-p40"]; p.Free() != 1 {
		t.Errorf("after the VM let go of it: %+v", p)
	}
	cards, err := site.service(t).GPUCards(context.Background(), "p40", kubeP40s, nil)
	if err != nil || len(cards) != 1 || cards[0].Free() || !strings.Contains(strings.Join(cards[0].Problems(), "|"), "A VM that ProxCloud did not make uses it") {
		t.Errorf("a mapping for servers: %+v, %v", cards, err)
	}
}

func TestKubernetesGPUIn(t *testing.T) {
	for want, cfg := range map[string]VMConfig{
		"p40": {"hostpci0": "0000:16:00", "hostpci1": "mapping=k8s-p40,pcie=1"},
		"":    {"hostpci0": "0000:16:00", "hostpci1": "mapping=gpu1,pcie=1", "tags": "g-p40x2"},
	} {
		if got := KubernetesGPUIn(cfg, kubeP40s); got != want {
			t.Errorf("%v: %q, want %q", cfg, got, want)
		}
	}
}

func TestDriverImageTakes(t *testing.T) {
	for id, want := range map[string]bool{
		"10de:1e02": true, "10de:2204": true, "10DE:2684": true, // TITAN RTX, RTX 3090, RTX 4090
		"10de:1df6": false, "10de:1b38": false, "1002:740f": false, "": false, "10de": false, "10de:zz": false, // V100S, P40, another maker
	} {
		if got := driverImageTakes(id); got != want {
			t.Errorf("%q: %v", id, got)
		}
	}
}
