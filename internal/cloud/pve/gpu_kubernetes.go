package pve

// gpu_kubernetes.go: the GPU cards that are set apart for Kubernetes nodes.
//
// The nodes of a node group are copies of one machine template, so none can be told which card is its own. The template
// names a mapping that holds many cards, one entry per card, and Proxmox gives each node a free one when it starts:
//
//	k8s-nvidia-3090: [node=a,path=…16:00.0] [node=a,path=…17:00.0] [node=b,path=…16:00.0]
//
// A server's card has a mapping of its own (gputopology.go); config.gpus says which mapping is of which kind. What counts
// here is how many cards of a node are free, not which. And one bad entry spoils the mapping on its node: Proxmox may pick
// it, and it starts no VM with the mapping while one entry does not fit the hardware. Such a node offers no card until the
// operator has mended it (GPUPool.Faults).

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
)

// kubernetesGPUPrefix begins the id of every mapping for Kubernetes nodes. Proxmox has no field for the mark in
// config.gpus, so this is what gpu-scan.py knows such a mapping by.
const kubernetesGPUPrefix = "k8s-"

// GPUPool is the cards of a Kubernetes mapping on one node.
type GPUPool struct {
	MappingID string
	Node      string
	Alias     string   // the GPU model
	Cards     []string // the PCI address of each
	// Holders are who has a card, once for each: a VM with two cards is in it twice. Which cards is not known.
	Holders []GPUHolder
	// Faults are why the node offers no card, each with what the operator has to mend.
	Faults []string
	// NodeDown: the node does not answer, so whether its cards are free, and still there, is not known.
	NodeDown bool
}

// Free is how many cards new Kubernetes nodes can get.
func (p GPUPool) Free() int {
	if p.NodeDown || len(p.Faults) > 0 {
		return 0
	}
	return max(0, len(p.Cards)-len(p.Holders))
}

// Problems says what an operator has to mend, Faults included.
func (p GPUPool) Problems() []string {
	out := []string{}
	if p.NodeDown {
		out = append(out, "The node does not answer, or did not check the mapping against its hardware")
	}
	return append(out, p.Faults...)
}

func (p *GPUPool) fault(card, what string) {
	if f := cmp.Or(card, "An entry") + ": " + what; !slices.Contains(p.Faults, f) {
		p.Faults = append(p.Faults, f)
	}
}

// take notes what a VM, or a hold, has of the pool. gpuUses can name one VM several times: what it names twice it has once.
func (p *GPUPool) take(u gpuUse) {
	n := u.count(p.MappingID)
	for _, d := range u.devs {
		for _, card := range p.Cards {
			if anyOf(strings.Fields(card), d.addrs) {
				p.fault(card, "VM "+strconv.Itoa(u.by.VMID)+" has it by its PCI address, so Proxmox can give it to a second one. Take it out of that VM or out of this mapping")
			}
		}
	}
	for i := range p.Holders {
		if n > 0 && u.by.VMID != 0 && p.Holders[i].VMID == u.by.VMID {
			p.Holders[i] = u.by
			n--
		}
	}
	for ; n > 0; n-- {
		p.Holders = append(p.Holders, u.by)
	}
}

// count is how many cards of a mapping u names.
func (u gpuUse) count(mapping string) (n int) {
	for _, d := range u.devs {
		if d.mapping == mapping {
			n++
		}
	}
	return n
}

// GPUPools are the cards for Kubernetes nodes, by node and mapping.
type GPUPools []GPUPool

// Count answers how many cards of a model there are, how many new nodes could still get, and the most that one of them can:
// its cards are all on one host.
func (pools GPUPools) Count(alias string) (total, free, perNode int) {
	for _, p := range pools {
		if p.Alias == alias {
			total += len(p.Cards)
			free += p.Free()
			perNode = max(perNode, min(p.Free(), maxHostPCI))
		}
	}
	return total, free, perNode
}

// Free answers how many cards of each mapping new nodes can get, per mapping and Proxmox node.
func (pools GPUPools) Free() map[string]map[string]int {
	out := map[string]map[string]int{}
	for _, p := range pools {
		if out[p.MappingID] == nil {
			out[p.MappingID] = map[string]int{}
		}
		out[p.MappingID][p.Node] = p.Free()
	}
	return out
}

// KubernetesGPUMapping is the mapping that the nodes of a new node group get their cards of a model from, "" when Proxmox has
// none or does not show it: the first by id, as in GPUPools, where the cards of a second one count as an error.
func (s *Service) KubernetesGPUMapping(ctx context.Context, alias string, aliasOf GPUAliasFunc) (string, error) {
	maps, err := s.C.ListPCIMappings(ctx)
	if err != nil {
		return "", err
	}
	var ids []string
	for _, m := range maps {
		if aliasOf(m.ID) == alias {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return "", nil
	}
	return slices.Min(ids), nil
}

// GPUPending answers the cards that are promised to machines which do not have them yet. It is asked with the VMs as GPUPools read
// them, and with how many cards of a mapping one of them has by its configuration: a promise is kept only by a VM that has its
// cards. One that is gone since an earlier read, or that has no card yet, keeps none, or its cards would be in neither.
type GPUPending func(vms []ClusterResource, has func(vmid int, mapping string) int) []GPUHold

// GPUPools reads the cards of the mappings that aliasOf names as Kubernetes ones, and who has them. holds is as for
// GPUCards: a server can hold a card whose mapping was marked a moment ago. promises (nil = none are known) reads before the VMs,
// as holds does, what the clusters are to have. No card is given out twice here even if the operator puts one into two mappings: the pool that names it offers
// none then, and a server's card counts as held while any mapping that names it is in use.
//
// ponytail: it reads the VMs of these nodes again after GPUCards has. Hand one read to both if a site with both kinds on
// one node ever feels it.
func (s *Service) GPUPools(ctx context.Context, aliasOf GPUAliasFunc, holds func(context.Context) ([]GPUHold, error), promises func(context.Context) (GPUPending, error)) (GPUPools, error) {
	maps, err := s.C.ListPCIMappings(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(maps, func(a, b PCIMapping) int { return cmp.Compare(a.ID, b.ID) })
	var entries []GPUSlot // of every mapping of Proxmox
	mappingOf := map[string]string{}
	for _, m := range maps {
		alias := aliasOf(m.ID)
		if _, has := mappingOf[alias]; !has {
			mappingOf[alias] = m.ID
		}
		for _, entry := range m.Map {
			entries = append(entries, slotOf(m.ID, alias, entry))
		}
	}
	var pools GPUPools
	nodes := map[string]bool{}
	for i, e := range entries {
		if e.Alias == "" || e.Node == "" {
			continue
		}
		at := slices.IndexFunc(pools, func(p GPUPool) bool { return p.MappingID == e.MappingID && p.Node == e.Node })
		if at < 0 {
			at, nodes[e.Node] = len(pools), true
			pools = append(pools, GPUPool{MappingID: e.MappingID, Node: e.Node, Alias: e.Alias})
			if !strings.HasPrefix(e.MappingID, kubernetesGPUPrefix) {
				pools[at].fault("Mapping "+e.MappingID, "The id of a mapping for Kubernetes nodes begins with "+kubernetesGPUPrefix+
					", or gpu-scan.py does not know it for one. Make it again with such an id")
			}
			if one := mappingOf[e.Alias]; one != e.MappingID {
				pools[at].fault("Mapping "+e.MappingID, "The nodes of a cluster get this model from "+one+". Put the cards of both into one mapping")
			}
		}
		p, card := &pools[at], strings.Join(e.Addrs, " ")
		if card != "" && !slices.Contains(p.Cards, card) {
			p.Cards = append(p.Cards, card)
		}
		switch {
		case card == "":
			p.fault(card, "It has no PCI address")
		case len(e.Addrs) > 1:
			p.fault(card, "One entry names several devices. Make one entry per card")
		case e.peers == "":
			p.fault(card, "Not scanned, so what else is in its IOMMU group is unknown. Copy the gpu-scan.py of this version to the node and run it there with --apply")
		case e.peers != "none": // also those that no mapping names
			for peer := range strings.SplitSeq(e.peers, ";") {
				p.fault(card, sharesGroup(peer))
			}
		}
		if len(e.groups) == 0 {
			p.fault(card, "The entry names no IOMMU group, so what else goes to a VM with the card is unknown. Turn on the IOMMU of the node, then make the entry again")
		}
		if e.Refused != "" && e.Refused != heldByName {
			p.fault(card, cmp.Or(gpuRefusals[e.Refused], "The scan refused it: "+e.Refused))
		}
		if !driverImageTakes(e.device) {
			p.fault(card, "The driver image does not support this card. It takes NVIDIA cards from Turing on")
		}
		for j, o := range entries {
			same, group := anyOf(e.Addrs, o.Addrs), anyOf(e.groups, o.groups)
			switch {
			case i == j || o.Node != e.Node || !same && !group:
			case o.MappingID != e.MappingID && same:
				p.fault(card, "Mapping "+o.MappingID+" names it too. Take it out of one of the two; a mapping can go once no VM has it")
			case o.MappingID != e.MappingID:
				p.fault(card, "Mapping "+o.MappingID+" has a device of the same IOMMU group, and a group only goes to one VM. Take the card out of this mapping, or the device out of that one")
			case same:
				p.fault(card, "Two entries name it. Remove one of them")
			default:
				p.fault(card, sharesGroup(strings.Join(o.Addrs, " ")))
			}
		}
	}
	if len(pools) == 0 {
		return nil, nil
	}
	var pending GPUPending
	if promises != nil {
		if pending, err = promises(ctx); err != nil {
			return nil, err
		}
	}
	uses, vms, silent, err := s.gpuUses(ctx, nodes, holds)
	if err != nil {
		return nil, err
	}
	if pending != nil {
		has := func(vmid int, mapping string) (n int) {
			for _, u := range uses {
				if u.by.VMID == vmid {
					n = max(n, u.count(mapping))
				}
			}
			return n
		}
		for _, h := range pending(vms, has) {
			var devs []hostPCIDev
			for _, id := range h.MappingIDs {
				devs = append(devs, hostPCIDev{mapping: id})
			}
			uses = append(uses, gpuUse{h.Node, devs, GPUHolder{Name: h.Name}})
		}
	}
	wrong := map[string]map[string][]string{} // node → mapping → what Proxmox finds wrong with its entries there
	for node := range nodes {
		if silent[node] {
			continue
		}
		read, cancel := context.WithTimeout(ctx, gpuReadTimeout)
		wrong[node], err = s.C.PCIMappingProblems(read, node)
		cancel()
		if err != nil && ctx.Err() != nil { // the caller has gone, which says nothing about the node
			return nil, err
		}
		if err != nil {
			slog.Warn("pve gpu: a node did not check its mappings", "node", node, "err", err)
			silent[node] = true
		}
	}
	for i := range pools {
		p := &pools[i]
		p.NodeDown = silent[p.Node]
		found, compared := wrong[p.Node][p.MappingID]
		if !compared && !p.NodeDown {
			p.fault("Mapping "+p.MappingID, "Proxmox does not have it any more, or does not show it to the token")
		}
		for _, w := range found {
			p.fault("Mapping "+p.MappingID, "Proxmox starts no VM with it on this node. "+strings.TrimSpace(w)+". Correct that entry or remove it")
		}
		slices.SortFunc(p.Cards, comparePCI)
		for _, u := range uses {
			if u.node == p.Node {
				p.take(u)
			}
		}
	}
	slices.SortStableFunc(pools, func(a, b GPUPool) int { return cmp.Compare(a.Node, b.Node) })
	return pools, nil
}

func sharesGroup(peer string) string {
	return "It is in one IOMMU group with " + peer + ", so only one VM can have both. Take it out of this mapping: it can be a card for servers"
}

// KubernetesGPUIn answers the model of a card in cfg that is set apart for Kubernetes nodes, "" = none: aliasOf names the
// mappings of these cards.
func KubernetesGPUIn(cfg VMConfig, aliasOf GPUAliasFunc) string {
	for _, d := range hostPCI(cfg) {
		if alias := aliasOf(d.mapping); alias != "" {
			return alias
		}
	}
	return ""
}

// driverImageTakes reports a card, by its vendor and device id, that the driver image has a driver for. In NVIDIA's lists
// every card that the open kernel module supports has a device id of 1e02 or higher, and no card before Turing has.
func driverImageTakes(id string) bool {
	vendor, device, _ := strings.Cut(strings.ToLower(id), ":")
	n, err := strconv.ParseUint(device, 16, 16)
	return vendor == "10de" && err == nil && n >= firstTuring
}
