package project

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// cloud_kamaji_placement.go decides how many replicas of a node group each PVE node runs. PVE clones a node image
// to node-local storage only on the template's own node, so a group is one MachineDeployment per node that holds the
// image. The chart alone splits the count evenly, blind to what is free: on a site without shared storage a full node
// still gets its share and its machines hang. From cluster chart 0.1.13 the portal writes the split
// (machinePlacement) by free memory, CPU and storage, and keeps it stable: a re-render never moves a running worker.
//
// The decision is the pure kamajiPlaceGroups; the handler only gathers the snapshot (kamajiSnapshot) under one lock
// per compute provider, so two creates cannot both take the last free node.

const placeLockLease = 2 * time.Minute // extended while the holder works (lock.ShedLock.Hold)

var placeLockWait = 30 * time.Second // a var for the tests

var errPVEUnavailable = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "proxmox cluster unavailable")

// errKamajiUnavailable: the management cluster could not be read for a placement.
var errKamajiUnavailable = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "managed kubernetes is not available")

// errKamajiSpread: a cluster asks for more workers while those it has cannot reach each other (kamajiOneNode).
var errKamajiSpread = httpx.NewError(http.StatusConflict, http.StatusConflict,
	"The workers of this cluster are on several Proxmox nodes and its network does not connect those nodes, so the workers cannot all reach each other. "+
		"It cannot get more workers. Create a new cluster, or lower the node groups until one Proxmox node has all workers and try again when the others are gone.")

// What a request to autoscale answers on a chart that has no autoscaler: the cluster's own, or the provider's.
var (
	errAutoscaleClusterChart = httpx.NewError(http.StatusConflict, http.StatusConflict,
		"Autoscaling needs a newer platform version of this cluster. Apply the platform update on the cluster page, then turn it on.")
	errAutoscaleProviderChart = httpx.NewError(http.StatusConflict, http.StatusConflict,
		"Autoscaling needs a newer platform version than this provider offers. Contact the operator.")
)

// kamajiCapacity is one snapshot of a compute provider for placing workers: its nodes, every VM with the workers that
// are decided and not cloned yet, and the state per node of the storage the cluster's worker disks go to.
type kamajiCapacity struct {
	nodes      []pve.Node
	vms        []pve.ClusterResource
	storage    map[string]pve.StorageNodeState // node → state of the cluster's storage there; a node without it is absent
	shared     bool
	reserve    map[string]int64
	overcommit float64
	headroom   float64
	only       string // the one node that gets new workers, "" for any (kamajiApplyPlacement)
	// cards are the free GPUs of each mapping for Kubernetes nodes, per node (pve.GPUPools.Free). readCards reads them, once,
	// when a group with GPUs needs a place: nothing else waits for that, or fails by it.
	cards     map[string]map[string]int
	readCards func() (map[string]map[string]int, *httpx.HTTPError)
}

// withCards fills cards if one of groups needs them.
func (c *kamajiCapacity) withCards(groups ...kamaji.GroupPlacement) (herr *httpx.HTTPError) {
	if c.cards == nil && c.readCards != nil && slices.ContainsFunc(groups, func(g kamaji.GroupPlacement) bool { return g.GPUs.Count > 0 }) {
		c.cards, herr = c.readCards()
	}
	return herr
}

// freeMem is each node's memory after what is taken on it (pve.CommittedMem), for the scale-down order.
func (c *kamajiCapacity) freeMem() map[string]int64 {
	out := map[string]int64{}
	used := pve.CommittedMem(c.nodes, c.vms)
	for _, n := range c.nodes {
		out[n.Node] = n.MaxMem - used[n.Node]
	}
	return out
}

// kamajiPendingWorkers are the workers Cluster API has been asked for, or may be asked for by an autoscaler, and Proxmox
// does not have yet, as VMs: a clone takes minutes, and the next create must not count that node as free. Per cluster of
// the region, per group and per node: what the group places there (the stored placement, else the even split) less its
// VMs there. A VM is the cluster's by its tag pc-k8s-<id>, which kamajiHydrateGroups puts on every worker, and the
// group's by its name (kamaji.WorkerNamePrefix); one without a name (its node is down) is taken for one of the cluster's
// smallest. A VM that is named for something else, a removed group whose machines are drained or another node, stands for
// none of them: it takes its own memory, and what is missing is still to come. A group that autoscales counts with its
// share of the maximum on each node: its maximum is held on the nodes, also against other customers. Where its
// MachineDeployments still allow more, or larger machines (kamaji.Service.ReadLive), that counts: a lower maximum, a fixed
// size, a move to other nodes and a removed group give room back once ArgoCD has applied them and the old objects are
// gone, not when they are asked for. disk is the bytes per node their root disks will take on storage: only clusters whose
// worker disks go there (values.proxmox.storage) count.
func kamajiPendingWorkers(clusters []kamaji.ClusterValues, vms []pve.ClusterResource, region, storage string) (out []pve.ClusterResource, disk map[string]int64) {
	disk = map[string]int64{}
	kamajiEachPending(clusters, vms, region, nil, func(c kamaji.ClusterValues, g kamaji.GroupPlacement, node string) {
		live := c.LiveSize[g.Name]
		out = append(out, pve.ClusterResource{Type: "qemu", Node: node, Name: c.ID + "-pending", MaxCPU: float64(max(g.Cores, live.Cores)), MaxMem: int64(max(g.MemoryMiB, live.MemoryMiB)) << 20})
		if digAnyStr(c.Values, "proxmox", "storage") == storage {
			// A removed fixed group's MachineDeployment has no size annotations. Zero means unknown, not overflow.
			size := int64(max(g.DiskGiB, live.DiskGiB))
			if g.DiskGiB < 0 || live.DiskGiB < 0 || size > (math.MaxInt64-disk[node])>>30 {
				disk[node] = math.MaxInt64
			} else {
				disk[node] += size << 30
			}
		}
	})
	return out, disk
}

// kamajiPendingGPUs are the cards that the workers of clusters with some will take, counted as in kamajiPendingWorkers but
// against the VMs that GPUPools counts the cards of: a worker whose VM has not got its cards yet, or has gone in a replacement, is
// still to take them.
func kamajiPendingGPUs(clusters []kamaji.ClusterValues, region string) pve.GPUPending {
	return func(vms []pve.ClusterResource, has func(vmid int, mapping string) int) (cards []pve.GPUHold) {
		kamajiEachPending(clusters, vms, region, func(g kamaji.GroupPlacement, vm pve.ClusterResource) bool {
			return has(vm.VMID, g.GPUs.Mapping) >= g.GPUs.Count
		}, func(c kamaji.ClusterValues, g kamaji.GroupPlacement, node string) {
			if g.GPUs.Count > 0 {
				cards = append(cards, pve.GPUHold{Node: node, MappingIDs: slices.Repeat([]string{g.GPUs.Mapping}, g.GPUs.Count),
					Name: "a node of cluster " + c.ID + " that has none yet"})
			}
		})
		return cards
	}
}

// kamajiEachPending calls pending for each worker that kamajiPendingWorkers describes. stands (nil: always) says whether a VM of a
// group is one of its workers already.
func kamajiEachPending(clusters []kamaji.ClusterValues, vms []pve.ClusterResource, region string, stands func(g kamaji.GroupPlacement, vm pve.ClusterResource) bool,
	pending func(c kamaji.ClusterValues, g kamaji.GroupPlacement, node string)) {
	for _, c := range clusters {
		if digAnyStr(c.Values, "proxmox", "region") != region {
			continue
		}
		groups := c.Groups()
		slices.SortStableFunc(groups, func(a, b kamaji.GroupPlacement) int { return cmp.Compare(a.MemoryMiB, b.MemoryMiB) })
		missing := make([]map[string]int, len(groups))
		for i, g := range groups {
			missing[i] = maps.Clone(g.Baseline())
			if live := c.Live[g.Name]; g.Autoscale || live != nil {
				missing[i] = kamajiHeld(g, live)
			}
		}
		unnamed := map[string]int{}
		for _, r := range vms {
			if r.Type != "qemu" || r.Template == 1 || !pve.HasTag(r.Tags, "pc-k8s-"+c.ID) {
				continue
			}
			of := -1
			for i, g := range groups {
				if strings.HasPrefix(r.Name, kamaji.WorkerNamePrefix(c.ID, g.Name, r.Node)) && (of < 0 || len(g.Name) > len(groups[of].Name)) {
					of = i
				}
			}
			if of >= 0 {
				if stands == nil || stands(groups[of], r) {
					missing[of][r.Node]--
				}
			} else if !strings.HasPrefix(r.Name, c.ID+"-") {
				unnamed[r.Node]++
			}
		}
		for i, g := range groups {
			for _, node := range slices.Sorted(maps.Keys(missing[i])) {
				n := max(0, missing[i][node])
				known := min(n, unnamed[node])
				unnamed[node] -= known
				for range n - known {
					pending(c, g, node)
				}
			}
		}
	}
}

// kamajiHeld is what a group holds on each node: its stored placement and share of the maximum, or live where more is
// asked for.
func kamajiHeld(g kamaji.GroupPlacement, live map[string]int) map[string]int {
	out := map[string]int{}
	for _, share := range []map[string]int{g.Baseline(), g.PlacementMax, live} {
		for node, n := range share {
			out[node] = max(out[node], n)
		}
	}
	return out
}

// kamajiDebitPendingDisk takes the root disks of pending workers off the storage state the placement reads: Proxmox
// still shows that space free. A shared storage is one pool seen from each node, so every node's state loses all of
// it.
func kamajiDebitPendingDisk(st map[string]pve.StorageNodeState, disk map[string]int64, shared bool) {
	var all int64
	if shared {
		for _, b := range disk {
			if b < 0 || b > math.MaxInt64-all {
				all = math.MaxInt64
				break
			}
			all += b
		}
	}
	for node, state := range st {
		used := disk[node]
		if shared {
			used = all
		}
		if used < 0 || used >= state.Avail {
			state.Avail = 0
		} else {
			state.Avail -= used
		}
		st[node] = state
	}
}

// holdsTemplate: does the snapshot show template vmid on node? A template that was removed, or moved, cannot be
// cloned there whatever the provider's version matrix still says.
func (c *kamajiCapacity) holdsTemplate(node string, vmid int) bool {
	return kamaji.WorkerTemplatePresent(c.vms, node, vmid)
}

// place puts add more replicas of g next to have, on the nodes of its image that have the cluster's storage and still
// hold the template. fit is how many found room; withStorage and allowed count the nodes that passed each condition.
func (c *kamajiCapacity) place(g kamaji.GroupPlacement, have map[string]int, add int) (out map[string]int, fit, withStorage, allowed int) {
	if g.DiskGiB <= 0 || g.DiskGiB > kamaji.MaxRootVolumeGiB {
		return nil, 0, 0, 0
	}
	nodes, templates := map[string]bool{}, kamaji.ImageTemplates(g.Image)
	for _, node := range g.Nodes() {
		if !c.storage[node].Active || (c.only != "" && node != c.only) {
			continue
		}
		withStorage++
		if c.holdsTemplate(node, templates[node]) {
			nodes[node] = true
		}
	}
	out, c.vms, fit = pve.PlaceReplicas(c.nodes, c.vms, pve.SchedReq{
		VCPUs: g.Cores, RAMMb: int64(g.MemoryMiB), OvercommitCPU: c.overcommit, AllowedNodes: nodes,
		Storage: c.storage, DiskBytes: int64(g.DiskGiB) << 30, HeadroomPct: c.headroom, ReserveMem: c.reserve,
		Cards: c.cards[g.GPUs.Mapping], CardsEach: g.GPUs.Count,
	}, have, add, c.shared)
	return out, fit, withStorage, len(nodes)
}

// placeNew is place, or the refusal of a request whose add replicas do not all fit. What they are for is said by most:
// the maximum of a group that autoscales, or workers that are made now.
func (c *kamajiCapacity) placeNew(g kamaji.GroupPlacement, have map[string]int, add int, most bool) (map[string]int, *httpx.HTTPError) {
	refuse := func(format string, args ...any) (map[string]int, *httpx.HTTPError) {
		if c.only != "" {
			format += " All workers of this cluster must run on the same Proxmox node, because its network does not connect the nodes."
		}
		return nil, httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("Node group %q: ", g.Name)+fmt.Sprintf(format, args...))
	}
	if herr := c.withCards(g); herr != nil {
		return nil, herr
	}
	carded := add // how many of add have their GPUs, whatever else they need
	if g.GPUs.Count > 0 {
		carded = 0
		for node, free := range c.cards[g.GPUs.Mapping] {
			if slices.Contains(g.Nodes(), node) && (c.only == "" || node == c.only) {
				carded += free / g.GPUs.Count
			}
		}
	}
	out, fit, withStorage, allowed := c.place(g, have, add)
	size := fmt.Sprintf("(flavor %s: %d vCPU, %d MB, %d GiB disk)", g.Flavor, g.Cores, g.MemoryMiB, g.DiskGiB)
	switch {
	case c.only != "" && withStorage == 0 && slices.Contains(g.Nodes(), c.only):
		return refuse("the cluster's storage is not available on the Proxmox node of its workers. Contact the operator.")
	case c.only != "" && allowed == 0:
		return refuse("the Proxmox node of the cluster's workers does not have the group's image. Contact the operator.")
	case withStorage == 0:
		return refuse("no node that holds this version's image has the cluster's storage. Contact the operator.")
	case allowed == 0:
		return refuse("no node still holds the group's image. Contact the operator.")
	case carded < add:
		return refuse("only %d of %d new workers can get their GPUs (%d x %s on one Proxmox node that has the node image with the driver). "+
			"The GPUs for a maximum are held from the start. Ask for fewer workers, choose another flavor, or contact the operator.", carded, add, g.GPUs.Count, g.GPUs.Model)
	case fit < add && most:
		return refuse("only %d of %d new workers fit for its maximum of %d %s. The room for the maximum is held from the start. "+
			"Lower the maximum, choose a smaller flavor, or contact the operator.", fit, add, g.Max, size)
	case fit < add:
		return refuse("only %d of %d new workers fit %s. Reduce the count, choose a smaller flavor, or contact the operator.", fit, add, size)
	}
	return out, nil
}

// pickOnly sets only to the first node, in the order PickNode ranks them, on which all groups fit at their most.
func (c *kamajiCapacity) pickOnly(groups []kamaji.GroupPlacement) *httpx.HTTPError {
	if herr := c.withCards(groups...); herr != nil {
		return herr
	}
	free := c.freeMem()
	rank := func(a, b pve.Node) int {
		return cmp.Or(cmp.Compare(free[b.Node]-c.reserve[b.Node], free[a.Node]-c.reserve[a.Node]), cmp.Compare(a.Node, b.Node))
	}
	for _, n := range slices.SortedFunc(slices.Values(c.nodes), rank) {
		try := *c
		try.only, try.vms, try.storage, try.cards = n.Node, slices.Clip(c.vms), maps.Clone(c.storage), map[string]map[string]int{}
		for id, free := range c.cards {
			try.cards[id] = maps.Clone(free)
		}
		if !slices.ContainsFunc(groups, func(g kamaji.GroupPlacement) bool {
			_, fit, _, _ := try.place(g, nil, g.Most())
			return fit < g.Most()
		}) {
			c.only = n.Node
			return nil
		}
	}
	return httpx.NewError(http.StatusConflict, http.StatusConflict,
		"The network of this cluster does not connect Proxmox nodes, so all its workers must run on the same node, and no node has this version's image and room for all of them. "+
			"A group that autoscales counts at its maximum. Ask for fewer or smaller workers, choose a network that connects the nodes, or contact the operator.")
}

// kamajiTakeHeld puts up to add more replicas next to have where the group holds room already (held, which the snapshot
// counts as used), on the node with the fewest of the group first. It returns how many are left to place.
func kamajiTakeHeld(have, held map[string]int, nodes []string, add int) (map[string]int, int) {
	out := maps.Clone(have)
	for ; add > 0; add-- {
		pick := ""
		for _, node := range nodes {
			if out[node] < held[node] && (pick == "" || out[node] < out[pick]) {
				pick = node
			}
		}
		if pick == "" {
			break
		}
		out[pick]++
	}
	return out, add
}

// reserveRootDisks charges disks whose node is already decided, including the extra space for a resize.
func (c *kamajiCapacity) reserveRootDisks(group, node string, sizeGiB, count int) *httpx.HTTPError {
	if sizeGiB <= 0 || count > kamaji.MaxRootVolumeGiB/sizeGiB || !pve.StorageHasRoom(c.storage[node], int64(sizeGiB*count)<<30, c.headroom) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("Node group %q: not enough storage for worker root disks. Reduce rootVolumeGiB or contact the operator.", group))
	}
	kamajiDebitPendingDisk(c.storage, map[string]int64{node: int64(sizeGiB*count) << 30}, c.shared)
	return nil
}

// A retained worker already holds its old root disk, but a larger disk needs room even when the count is unchanged.
func kamajiGrowRootDisks(old, next kamaji.GroupPlacement, placement map[string]int, read func() (*kamajiCapacity, *httpx.HTTPError)) *httpx.HTTPError {
	if old.Name == "" || next.DiskGiB <= old.DiskGiB {
		return nil
	}
	before := kamajiHeld(old, nil)
	if next.Autoscale && len(old.PlacementMax) > 0 {
		placement = kamaji.LowerMax(old.PlacementMax, nil, placement, next.Max, next.Nodes())
	}
	extra := next.DiskGiB - max(0, old.DiskGiB)
	for node, n := range placement {
		kept := min(n, before[node])
		if kept <= 0 {
			continue
		}
		c, herr := read()
		if herr != nil {
			return herr
		}
		if herr := c.reserveRootDisks(next.Name, node, extra, kept); herr != nil {
			return herr
		}
	}
	return nil
}

// kamajiPlaceGroups decides the placement of every group of next, in order. prev is what the cluster runs (nil at
// create). Only new replicas and larger root disks need a snapshot; the groups of one call share it and what
// they take from it. unready is per group and node (nil when unknown). freeMem is each node's free memory for the
// scale-down order, asked for at most once and only when a group shrinks and no snapshot was taken; it may be nil or
// return nil, and that criterion is then skipped. New replicas go first where the group holds room already (PlacementMax
// of prev). All or nothing: the first group that does not fit refuses the request.
func kamajiPlaceGroups(prev, next []kamaji.GroupPlacement, snapshot func() (*kamajiCapacity, *httpx.HTTPError), unready map[string]map[string]int, freeMem func() map[string]int64) ([]map[string]int, *httpx.HTTPError) {
	var snap *kamajiCapacity
	read := func() (*kamajiCapacity, *httpx.HTTPError) {
		var herr *httpx.HTTPError
		if snap == nil && snapshot != nil {
			snap, herr = snapshot()
		}
		if snap == nil && herr == nil {
			return nil, errPVEUnavailable
		}
		return snap, herr
	}
	var free map[string]int64
	freeRead := false
	out := make([]map[string]int, 0, len(next))
	remaining := kamaji.MaxRootVolumeGiB
	for _, g := range next {
		if herr := kamajiCountRootDisk(&remaining, g.Name, g.DiskGiB, g.Most()); herr != nil {
			return nil, herr
		}
		nodes := g.Nodes()
		// Where its machines are now. Replicas on a node the image string no longer names are placed again as new.
		have, held, total := map[string]int{}, map[string]int(nil), 0
		var old kamaji.GroupPlacement
		if i := slices.IndexFunc(prev, func(p kamaji.GroupPlacement) bool { return p.Name == g.Name }); i >= 0 {
			old = prev[i]
			held = old.PlacementMax
			for node, n := range old.Baseline() {
				if slices.Contains(nodes, node) && n > 0 {
					have[node] = n
					total += n
				}
			}
		}
		switch delta := g.Count - total; {
		case delta == 0:
		case delta < 0:
			switch {
			case snap != nil:
				free = snap.freeMem()
			case !freeRead && freeMem != nil:
				free, freeRead = freeMem(), true
			}
			have = pve.RemoveReplicas(have, -delta, unready[g.Name], free)
		default:
			if have, delta = kamajiTakeHeld(have, held, nodes, delta); delta == 0 {
				break
			}
			c, herr := read()
			if herr != nil {
				return nil, herr
			}
			if have, herr = c.placeNew(g, have, delta, false); herr != nil {
				return nil, herr
			}
		}
		if herr := kamajiGrowRootDisks(old, g, have, read); herr != nil {
			return nil, herr
		}
		out = append(out, have)
	}
	return out, nil
}

// kamajiCheckClone checks an edit on a potentially pinned node, only if it needs a clone. Before is zero for a new group.
type kamajiCheckClone func(node string, before, after kamaji.GroupPlacement, running int, oneNode func() (bool, error)) error

// kamajiApplyPlacement places the groups of rendered (NodeGroupValues' output, images resolved) against prev and
// writes machinePlacement into each, and machinePlacementMax into each that autoscales. live is how many machines the
// cluster's groups run per node, and may be scaled to (kamaji.Service.LiveReplicas); it is read when a group autoscales
// before or after the edit, and when a node returns into a fixed group's image so the kept old deployment there can
// keep its workers; it is nil at a create. Its unready then takes the place of the parameter: of two reads the
// autoscaler can add a machine in between, which would count as built.
//
// A maximum is held on the nodes: the snapshot counts every group's shares as used (kamajiPendingWorkers), this
// cluster's too, so a group keeps the shares it holds and only what it asks for on top is placed. What does not fit is
// refused, and so is a request that needs a place while Proxmox cannot be read.
//
// oneNode says whether the cluster's network ends at the Proxmox node (kamajiOneNode; nil: it does not). It is asked when
// the request wants more (kamajiMore), needs placement, or needs to check a clone on the cluster's node. In a simple zone,
// new workers go to the cluster's node, or at create to one that can take them all. A cluster on several nodes gets no
// more workers; other edits are placed as in another zone.
func kamajiApplyPlacement(prev []kamaji.GroupPlacement, rendered []any, snapshot func() (*kamajiCapacity, *httpx.HTTPError), unready map[string]map[string]int, freeMem func() map[string]int64, live kamajiLive, oneNode func() (bool, error), checkClone kamajiCheckClone) error {
	next := kamaji.GroupPlacements(map[string]any{"nodeGroups": rendered})
	if len(next) != len(rendered) {
		return fmt.Errorf("kamaji: %d node groups rendered, %d read back", len(rendered), len(next))
	}
	asked := slices.Clone(next) // before kamajiTemporaryCounts
	scales := func(g kamaji.GroupPlacement) bool { return g.Autoscale }
	// A node that comes back into a group's image before a move has ended may still hold the group's kept old
	// MachineDeployment. Reading what runs lets a fixed group keep those workers in its baseline instead of rendering
	// the returned object at 0 while the replacements are not ready.
	returns := slices.ContainsFunc(next, func(g kamaji.GroupPlacement) bool {
		i := slices.IndexFunc(prev, func(p kamaji.GroupPlacement) bool { return p.Name == g.Name })
		return i >= 0 && slices.ContainsFunc(g.Nodes(), func(node string) bool { return !slices.Contains(prev[i].Nodes(), node) })
	})
	var running, most map[string]map[string]int
	var addressErr *httpx.HTTPError
	if live != nil && (slices.ContainsFunc(prev, scales) || slices.ContainsFunc(next, scales) || returns) {
		var err error
		if running, most, unready, err = live(); err != nil {
			return errKamajiUnavailable.WithCause(err)
		}
		// A pinned cluster cannot move. Check its clone source before reporting the cost of a move.
		addressErr = kamajiTemporaryCounts(prev, next, running, most)
	}
	// What each group holds, before its baseline is taken from what runs. A group that goes to a larger flavor holds
	// nothing: its room was counted at the smaller size. That goes for its minimum too: what runs is its baseline then, and
	// what is asked for and not Ready yet must fit where it is (kamajiPlaceUnbuilt).
	// ponytail: until the edit is written the snapshot counts the old room next to the new one, so such an edit can be
	// refused where it would just fit. Running machines are checked for disk growth, not for more CPU or memory.
	grown := map[string]bool{}
	more := kamajiMore(prev, asked, running)
	home, spread := "", false // the node with a worker or a share of the cluster, and whether there are more of them
	prev = slices.Clone(prev)
	for i, p := range prev {
		for node, n := range kamajiHeld(p, most[p.Name]) {
			if n > 0 {
				home, spread = node, spread || (home != "" && home != node)
			}
		}
		if j := slices.IndexFunc(next, func(g kamaji.GroupPlacement) bool { return g.Name == p.Name }); j >= 0 {
			prev[i].PlacementMax = kamajiHeld(p, most[p.Name])
			// A group with GPUs grows by its disk alone, and keeps its room: its cards are taken by nobody but itself.
			if g := next[j]; g.GPUs.Count == 0 && (g.Cores > p.Cores || g.MemoryMiB > p.MemoryMiB || g.DiskGiB > p.DiskGiB) {
				prev[i].PlacementMax, grown[p.Name] = nil, true
			}
		}
	}
	held := map[string]map[string]int{}
	for _, p := range prev {
		held[p.Name] = p.PlacementMax
	}
	if running != nil {
		prev = kamajiLiveBaseline(prev, next, running, grown)
		prev = kamajiReturnedBaseline(prev, next, running)
	}
	if oneNode != nil {
		oneNode = sync.OnceValues(oneNode)
		if more && addressErr == nil { // also where the room is held already, and no snapshot is taken
			switch one, err := oneNode(); {
			case err != nil:
				return errPVEUnavailable.WithCause(err)
			case one && spread:
				return errKamajiSpread
			}
		}
		if checkClone != nil && home != "" && !spread {
			for _, g := range asked {
				var old kamaji.GroupPlacement
				if i := slices.IndexFunc(prev, func(p kamaji.GroupPlacement) bool { return p.Name == g.Name }); i >= 0 {
					old = prev[i]
				}
				if err := checkClone(home, old, g, running[g.Name][home], oneNode); err != nil {
					return err
				}
			}
		}
		if read := snapshot; !spread {
			snapshot = func() (*kamajiCapacity, *httpx.HTTPError) {
				one, err := oneNode()
				if err != nil {
					return nil, errPVEUnavailable.WithCause(err)
				}
				snap, herr := read()
				if herr != nil || !one {
					return snap, herr
				}
				if snap.only = home; home == "" {
					herr = snap.pickOnly(next)
				} else {
					herr = kamaji.CheckWorkerNode(snap.vms, home)
				}
				return snap, herr
			}
		}
	}
	if addressErr != nil {
		return addressErr
	}
	// The minimum of every group first, then the maxima on what is left of the same snapshot.
	snapshot = sync.OnceValues(snapshot)
	for _, g := range next {
		if grown[g.Name] && running != nil && (g.Autoscale || slices.ContainsFunc(prev, func(p kamaji.GroupPlacement) bool { return p.Name == g.Name && p.Autoscale })) {
			if herr := kamajiPlaceUnbuilt(g, unready[g.Name], snapshot); herr != nil {
				return herr
			}
		}
	}
	placed, herr := kamajiPlaceGroups(prev, next, snapshot, unready, freeMem)
	if herr != nil {
		return herr
	}
	for i, g := range next {
		group, _ := rendered[i].(map[string]any)
		if err := kamaji.SetPlacement(group, placed[i]); err != nil {
			return err
		}
		if !g.Autoscale {
			continue
		}
		share := kamaji.LowerMax(held[g.Name], running[g.Name], placed[i], g.Max, g.Nodes())
		if _, sum := kamajiKept(g, share); sum < g.Max {
			snap, herr := snapshot()
			if herr != nil {
				return herr
			}
			if share, herr = snap.placeNew(g, share, g.Max-sum, true); herr != nil {
				return herr
			}
		}
		if err := kamaji.SetPlacementMax(group, share); err != nil {
			return err
		}
	}
	return nil
}

// kamajiMore says whether next asks for more workers, one more group or a higher maximum than prev. The API knows a group
// by its name only: a new name that asks for no more than a group that is gone from next is that group renamed, and its
// workers are made again.
func kamajiMore(prev, next []kamaji.GroupPlacement, running map[string]map[string]int) bool {
	in := func(groups []kamaji.GroupPlacement, name string) bool {
		return slices.ContainsFunc(groups, func(g kamaji.GroupPlacement) bool { return g.Name == name })
	}
	left := slices.Clone(prev)
	for _, g := range next {
		added, best := !in(prev, g.Name), -1
		for i, p := range left {
			has := p.Count
			if p.Autoscale {
				_, runs := kamajiKept(p, running[p.Name])
				has = max(has, runs)
			}
			if (p.Name == g.Name || (added && !in(next, p.Name))) && g.Count <= has && g.Limit() <= p.Limit() &&
				(best < 0 || p.Limit() < left[best].Limit()) { // the smallest that will do, so the order of next does not matter
				best = i
			}
		}
		if best < 0 {
			return true
		}
		left = slices.Delete(left, best, best+1)
	}
	return false
}

// kamajiPlaceUnbuilt refuses the larger flavor of g where a machine its MachineDeployments ask for is not Ready and does
// not fit at the new size: Cluster API makes it on that node, whatever is free there. unready is how many per node.
func kamajiPlaceUnbuilt(g kamaji.GroupPlacement, unready map[string]int, snapshot func() (*kamajiCapacity, *httpx.HTTPError)) *httpx.HTTPError {
	templates := kamaji.ImageTemplates(g.Image)
	for _, node := range g.Nodes() {
		n := unready[node]
		if n == 0 {
			continue
		}
		snap, herr := snapshot()
		if herr != nil {
			return herr
		}
		there := g
		there.Image = fmt.Sprintf("%s=%d", node, templates[node])
		if _, herr := snap.placeNew(there, nil, n, false); herr != nil {
			return herr
		}
	}
	return nil
}

// kamajiLiveBaseline is prev with the machines that run in place of the stored placement, for every group that
// autoscales before or after the edit: the stored one holds bounds there, and taking a group back to a fixed size from
// its minimum would move machines. A node keeps its stored share only while ArgoCD has not made its MachineDeployment.
//
// A group that stays autoscaled, on nodes it keeps, with a count its stored shares already hold keeps those: they are
// where the autoscaler has the minimum or is still bringing it, or where an earlier edit is moving the group to. From
// the machines that run, an edit of another group would place the rest of a minimum again that found no room yet, and be
// refused. A group that goes to a larger flavor (grown) keeps none: only what runs is not placed again. It runs after
// kamajiTemporaryCounts.
func kamajiLiveBaseline(prev, next []kamaji.GroupPlacement, running map[string]map[string]int, grown map[string]bool) []kamaji.GroupPlacement {
	out := slices.Clone(prev)
	for i, p := range out {
		j := slices.IndexFunc(next, func(g kamaji.GroupPlacement) bool { return g.Name == p.Name })
		if j < 0 || (!p.Autoscale && !next[j].Autoscale) {
			continue
		}
		stored := p.Baseline()
		held, _ := kamajiKept(next[j], stored)
		leaves := false // a node the values name, with machines on it
		for node, n := range running[p.Name] {
			leaves = leaves || (n > 0 && slices.Contains(p.Nodes(), node) && !slices.Contains(next[j].Nodes(), node))
		}
		if p.Autoscale && next[j].Autoscale && !leaves && next[j].Count <= held && !grown[p.Name] {
			continue
		}
		base := maps.Clone(stored)
		if grown[p.Name] {
			for _, node := range p.Nodes() {
				base[node] = 0 // said, not left out: an empty placement reads as the even split
			}
		}
		maps.Copy(base, running[p.Name])
		out[i].Placement = base
	}
	return out
}

// kamajiReturnedBaseline puts the workers that still run on a node coming back into a fixed group's image into prev's
// placement. The node was not in the image before the edit, so the stored placement could not name it; without this
// the chart would render the kept old MachineDeployment there at 0 before the group's replacements are ready.
func kamajiReturnedBaseline(prev, next []kamaji.GroupPlacement, running map[string]map[string]int) []kamaji.GroupPlacement {
	out := slices.Clone(prev)
	for i := range out {
		j := slices.IndexFunc(next, func(g kamaji.GroupPlacement) bool { return g.Name == out[i].Name })
		if j < 0 || out[i].Autoscale || next[j].Autoscale {
			continue // an autoscaled group keeps all that runs in kamajiLiveBaseline
		}
		var base map[string]int
		for node, n := range running[out[i].Name] {
			if n <= 0 || slices.Contains(out[i].Nodes(), node) || !slices.Contains(next[j].Nodes(), node) {
				continue
			}
			if base == nil {
				base = maps.Clone(out[i].Baseline())
			}
			base[node] = n
		}
		if base != nil {
			out[i].Placement = base
		}
	}
	return out
}

// Charts before 0.1.13 ignore machinePlacement. Check new and larger disks on the chart's even split.
// When a group moves, placeNew checks the whole worker, including its disk, on the receiving node.
func kamajiCheckOldChartMove(prev, next []kamaji.GroupPlacement, snapshot func() (*kamajiCapacity, *httpx.HTTPError)) *httpx.HTTPError {
	var snap *kamajiCapacity
	read := func() (*kamajiCapacity, *httpx.HTTPError) {
		if snap != nil {
			return snap, nil
		}
		if snapshot == nil {
			return nil, errPVEUnavailable
		}
		var herr *httpx.HTTPError
		if snap, herr = snapshot(); herr != nil {
			return nil, herr
		}
		if snap == nil {
			return nil, errPVEUnavailable
		}
		return snap, nil
	}
	for _, g := range next {
		var old kamaji.GroupPlacement
		if i := slices.IndexFunc(prev, func(p kamaji.GroupPlacement) bool { return p.Name == g.Name }); i >= 0 {
			old = prev[i]
		}
		oldNodes, newNodes := old.Nodes(), g.Nodes()
		moving := old.Name != "" && !slices.Equal(oldNodes, newNodes)
		old.Placement = kamaji.EvenSplit(old.Count, oldNodes)
		newSplit := kamaji.EvenSplit(g.Count, newNodes)
		if herr := kamajiGrowRootDisks(old, g, newSplit, read); herr != nil {
			return herr
		}
		for _, node := range newNodes {
			need := newSplit[node] - old.Placement[node]
			if need <= 0 {
				continue
			}
			c, herr := read()
			if herr != nil {
				return herr
			}
			if moving {
				there := g
				there.Image = fmt.Sprintf("%s=%d", node, kamaji.ImageTemplates(g.Image)[node])
				_, herr = c.placeNew(there, nil, need, false)
			} else {
				herr = c.reserveRootDisks(g.Name, node, g.DiskGiB, need)
			}
			if herr != nil {
				return herr
			}
		}
	}
	return nil
}

// kamajiKept sums placement over the nodes that hold g's image, and over all of them.
func kamajiKept(g kamaji.GroupPlacement, placement map[string]int) (kept, all int) {
	nodes := g.Nodes()
	for node, n := range placement {
		all += n
		if slices.Contains(nodes, node) {
			kept += n
		}
	}
	return kept, all
}

// kamajiTemporaryCounts raises the count to place of every group that autoscales and leaves a node with machines on it,
// from its minimum to what it ran before the move. The old machines go once the new ones are ready (kamaji
// dueMachineDeployments): placed for the minimum, a group of 8 with a minimum of 1 would lose all 8 for one. kamaji's
// settleAutoscale brings the shares back to the minimum when the old machines are gone.
//
// The old and the new machines run side by side, so while a group moves the cluster's kamajiWorkerAddrs addresses must
// hold the most of everything (kamajiAddresses): with fewer the group would wait for ever for addresses that its old
// machines, another group or its own growth on one node keep. An edit that starts a move, or asks for more in the middle
// of one, is refused where they do not. One that asks for no more than the values before it is not.
//
// What it ran is what runs on the nodes prev, the values before the edit, names. With machines on any other node a move
// is under way already, and prev places what ran before that one: the old machines and their replacements together are
// not what the group ran, and counted as that every further edit would make it larger. That placement counts up to the
// maximum, or to what runs where that is more: a minimum taken back before it was reached is not kept.
func kamajiTemporaryCounts(prev, next []kamaji.GroupPlacement, running, most map[string]map[string]int) *httpx.HTTPError {
	moves, starts := -1, false // a group that moves, and whether this edit starts that: such a one before the others
	for i := range next {
		g := &next[i]
		kept, all := kamajiKept(*g, running[g.Name])
		if !g.Autoscale || kept == all {
			continue
		}
		ran, begins := all, true
		if i := slices.IndexFunc(prev, func(p kamaji.GroupPlacement) bool { return p.Name == g.Name }); i >= 0 {
			named, _ := kamajiKept(prev[i], running[g.Name])
			if named < all {
				placed, _ := kamajiKept(prev[i], prev[i].Baseline())
				ran = max(named, min(placed, max(g.Max, all)))
			}
			begins = kept < named
		}
		g.Count = max(g.Count, kept, ran)
		if begins || !starts {
			moves, starts = i, begins
		}
	}
	if moves < 0 {
		return nil
	}
	need := kamajiAddresses(next, running, most)
	over := need - kamajiWorkerAddrs
	if over <= 0 || over <= kamajiAddresses(prev, running, most)-kamajiWorkerAddrs {
		return nil
	}
	g := next[moves]
	if !starts {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(
			"Node group %q is moving to other Proxmox nodes, and its old and new workers need addresses side by side until that has ended. "+
				"With this change the cluster may need %d worker addresses, and it has %d. Every group counts at its maximum, and so do the nodes the workers leave. "+
				"Wait until the move has ended, or ask for fewer workers.", g.Name, need, kamajiWorkerAddrs))
	}
	kept, all := kamajiKept(g, running[g.Name])
	need = max(g.Count, g.Most()) - kept
	return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(
		"Node group %q: this version's image is not on the Proxmox nodes of %d of its workers. Moving them needs %d free worker addresses and the cluster has %d. "+
			"Every group counts at its maximum, and so do the nodes the workers leave. Reduce the groups and their maxima first, wait until a move that is under way has ended, "+
			"or ask the operator to put the image on those nodes.", g.Name, all-kept, need, max(0, need-over)))
}

// kamajiAddresses is the most worker addresses the cluster may need with groups: each group at its maximum, at what it
// places or runs on the nodes its image names or at what its MachineDeployments still allow there, whichever is most, and
// next to that all that the nodes it leaves, and the groups that left, still allow.
func kamajiAddresses(groups []kamaji.GroupPlacement, running, most map[string]map[string]int) int {
	total := 0
	left := func(g kamaji.GroupPlacement) {
		for node, n := range running[g.Name] {
			if !slices.Contains(g.Nodes(), node) {
				total += max(n, most[g.Name][node])
			}
		}
	}
	for _, g := range groups {
		placed, _ := kamajiKept(g, g.Baseline())
		runs, _ := kamajiKept(g, running[g.Name])
		allowed, _ := kamajiKept(g, most[g.Name])
		total += max(g.Count, g.Most(), placed, runs, allowed)
		left(g)
	}
	for name := range running {
		if !slices.ContainsFunc(groups, func(g kamaji.GroupPlacement) bool { return g.Name == name }) {
			left(kamaji.GroupPlacement{Name: name})
		}
	}
	return total
}

// kamajiPlaceCreate places the node groups of a cluster about to be made and writes each decision into the spec,
// from where BuildValues renders it.
func kamajiPlaceCreate(d kamaji.ClusterDefaults, spec *kamaji.ClusterSpec, snapshot func() (*kamajiCapacity, *httpx.HTTPError), oneNode func() (bool, error)) error {
	rendered := kamaji.NodeGroupValues(d, spec.Version, spec.NodeGroups)
	if err := kamajiApplyPlacement(nil, rendered, snapshot, nil, nil, nil, oneNode, nil); err != nil {
		return err
	}
	for i, g := range kamaji.GroupPlacements(map[string]any{"nodeGroups": rendered}) {
		spec.NodeGroups[i].Placement, spec.NodeGroups[i].PlacementMax = g.Placement, g.PlacementMax
	}
	return nil
}

// kamajiOneNode reports whether the VMs on bridge reach only those on their own Proxmox node: it is a vnet of a simple
// zone, which is a separate bridge on every node, on a site with more than one.
func (h *Handler) kamajiOneNode(ctx context.Context, compute *externalservice.ExternalService, bridge string) (bool, error) {
	ps, err := h.pveFor(compute)
	if err != nil {
		return false, err
	}
	return kamaji.WorkersOnOneNode(ctx, ps, bridge)
}

// SpreadClusters are the clusters of the Kubernetes provider es whose workers cannot all reach each other, with the Proxmox
// nodes they are on: more than one, and a network in a simple zone. A cluster made before the placement read the zone can
// be so. A worker counts where its VM is, and a node also where an autoscaled group may make one. The map is never nil,
// and has what could be read beside an error.
func (h *Handler) SpreadClusters(ctx context.Context, es *externalservice.ExternalService, ks *kamaji.Service) (map[string][]string, error) {
	ctx, cancel := context.WithTimeout(ctx, kamajiReadTimeout)
	defer cancel()
	out := map[string][]string{}
	clusters, err := ks.ListClusterValues(ctx)
	if err != nil || len(clusters) == 0 {
		return out, err
	}
	services, err := h.esSvc.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return out, err
	}
	d := es.KamajiConfig().Defaults
	var errs []error
	for i := range services {
		compute := &services[i]
		if !compute.MayHoldWorkers(d) {
			continue
		}
		if err := h.kamajiSpreadOn(ctx, compute, clusters, out); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", compute.Name, err))
		}
	}
	return out, errors.Join(errs...)
}

// kamajiSpreadOn adds those of clusters to out that SpreadClusters finds on compute.
func (h *Handler) kamajiSpreadOn(ctx context.Context, compute *externalservice.ExternalService, clusters []kamaji.ClusterValues, out map[string][]string) error {
	ps, err := h.pveFor(compute)
	if err != nil {
		return err
	}
	vms, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	on, bridges := map[string][]string{}, map[string]string{}
	for _, c := range clusters {
		if nodes := kamajiWorkerNodes(c, vms); len(nodes) > 1 {
			on[c.ID], bridges[c.ID] = nodes, digAnyStr(c.Values, "proxmox", "network", "bridge")
		}
	}
	if len(on) == 0 {
		return nil
	}
	vnets, err := ps.C.ListSDNVnets(ctx)
	if err != nil {
		return err
	}
	zones, err := ps.C.ListSDNZones(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for id, nodes := range on {
		i := slices.IndexFunc(vnets, func(v pve.SDNVnet) bool { return v.Vnet == bridges[id] })
		if i < 0 {
			continue // a plain bridge
		}
		z := slices.IndexFunc(zones, func(z pve.SDNZone) bool { return z.Zone == vnets[i].Zone })
		if z < 0 {
			errs = append(errs, fmt.Errorf("proxmox does not list the zone of vnet %s", bridges[id]))
		} else if zones[z].Type == "simple" {
			out[id] = nodes
		}
	}
	return errors.Join(errs...)
}

// kamajiWorkerNodes are the Proxmox nodes with a worker of c among vms, and those where a group of it that autoscales may
// get one; none when vms has no worker of c.
func kamajiWorkerNodes(c kamaji.ClusterValues, vms []pve.ClusterResource) []string {
	nodes := map[string]bool{}
	for _, r := range vms {
		if r.Type == "qemu" && r.Template != 1 && pve.HasTag(r.Tags, "pc-k8s-"+c.ID) {
			nodes[r.Node] = true
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	for _, g := range c.Groups() {
		for node, n := range g.PlacementMax {
			if n > 0 {
				nodes[node] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(nodes))
}

// kamajiSnapshot reads the compute provider for a placement: nodes, VMs, the state of storage on each node, the
// memory kept for failover, and what is decided and not built yet: the workers of every cluster, with the maximum of
// each group that autoscales, and the servers whose create waits in the queue.
// The VM list holds only what the provider's token may audit; the nodes' used memory (pve.CommittedMem) covers the
// rest, the platform's own machines on a managed-services install among them. Their vCPUs are not counted.
func (h *Handler) kamajiSnapshot(ctx context.Context, ks *kamaji.Service, compute *externalservice.ExternalService, storage string) (*kamajiCapacity, *httpx.HTTPError) {
	ps, err := h.pveFor(compute)
	if err != nil {
		return nil, errPVEUnavailable
	}
	// What is decided is read before the VMs: what gets its VM in between is in both and counts once.
	marks, err := h.kamajiEverScaled(ctx)
	if err != nil {
		return nil, errKamajiUnavailable.WithCause(err)
	}
	clusters, err := ks.ListClusterValues(ctx)
	if err == nil {
		err = ks.ReadLive(ctx, clusters, marks[kamajiGPUMark(ks.ServiceID())])
	}
	if err != nil {
		return nil, errKamajiUnavailable.WithCause(err)
	}
	others, err := h.kamajiClustersOn(ctx, compute, ks.ServiceID())
	if err != nil {
		return nil, errKamajiUnavailable.WithCause(err)
	}
	clusters = append(clusters, others...)
	queued, err := h.pveQueuedServers(ctx, compute)
	if err != nil {
		return nil, errPVEUnavailable.WithCause(err)
	}
	nodes, nerr := ps.C.Nodes(ctx)
	vms, verr := ps.C.ClusterResources(ctx, "vm")
	caps, cerr := ps.C.DetectStorage(ctx)
	if nerr != nil || verr != nil || cerr != nil {
		return nil, errPVEUnavailable
	}
	reserve, err := ps.ReserveMem(ctx, vms)
	if err != nil {
		return nil, errPVEUnavailable
	}
	st := map[string]pve.StorageNodeState{}
	for node, state := range caps[storage].Nodes {
		if state.Active {
			st[node] = state
		}
	}
	pending, disk := kamajiPendingWorkers(clusters, vms, compute.PVERegion(), storage)
	kamajiDebitPendingDisk(st, disk, caps[storage].Shared)
	return &kamajiCapacity{
		nodes: nodes, vms: slices.Concat(vms, pending, queued(vms)),
		storage: st, shared: caps[storage].Shared, reserve: reserve,
		overcommit: compute.PVEOvercommitCPU(), headroom: compute.PVEStorageHeadroomPct(),
		readCards: func() (map[string]map[string]int, *httpx.HTTPError) {
			pools, err := h.kubernetesGPUs(ctx, ps, compute, func(context.Context) (pve.GPUPending, error) {
				return kamajiPendingGPUs(clusters, compute.PVERegion()), nil
			})
			if err != nil {
				return nil, errPVEUnavailable.WithCause(err)
			}
			for _, p := range pools {
				if wrong := p.Problems(); len(wrong) > 0 {
					slog.Warn("kamaji: a Proxmox node offers no GPUs for Kubernetes nodes", "serviceId", compute.ID, "node", p.Node, "mapping", p.MappingID, "problems", wrong)
				}
			}
			return pools.Free(), nil
		},
	}, nil
}

// kamajiClustersOn lists the clusters of every Kubernetes provider but skip whose workers run on compute, with their
// live sizes: what kamajiPendingWorkers holds against a placement on it. A provider without a cluster is not asked, and
// neither is one with shared workers: they do not autoscale, and their VMs are in a pool the portal may not see. Nor is
// one where no node group was ever set to autoscale (kamajiMarkScaled): this runs under the place lock, and a management
// cluster that hangs would hold up the servers of every customer on a site that never used the feature. Its workers that
// are still being cloned then do not count, as before autoscaling. One that is asked and cannot be read fails the
// placement, also when no row of it autoscales: a row can be older than the last edit, and after a switch back to a fixed
// size the MachineDeployments keep the old maximum until ArgoCD has applied it. One where a node group ever had GPUs is asked too,
// fixed size or not: a card is one or none, and which one a node gets is only known once it starts.
func (h *Handler) kamajiClustersOn(ctx context.Context, compute *externalservice.ExternalService, skip string) ([]kamaji.ClusterValues, error) {
	if h.kamajiFor == nil || h.esSvc == nil {
		return nil, nil
	}
	services, err := h.esSvc.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return nil, err
	}
	scaled, err := h.kamajiEverScaled(ctx)
	if err != nil {
		return nil, err
	}
	var out []kamaji.ClusterValues
	for i := range services {
		es := &services[i]
		if !es.IsKamaji() || es.ID == skip {
			continue
		}
		d := es.KamajiConfig().Defaults
		if d.Shared != nil || !compute.MayHoldWorkers(d) {
			continue
		}
		rows, err := h.cloud.FindByServiceAndType(ctx, es.ID, cloud.TypeKubernetesCluster)
		if err != nil {
			return nil, err
		}
		scales := slices.ContainsFunc(rows, func(r cloud.CloudResource) bool { return slices.ContainsFunc(nodeGroupsWanted(&r), autoscales) })
		if len(rows) == 0 || !scaled[es.ID] && !scaled[kamajiGPUMark(es.ID)] && !scales {
			continue
		}
		clusters, err := h.kamajiLiveClusters(ctx, es)
		if err != nil {
			return nil, err
		}
		out = append(out, clusters...)
	}
	return out, nil
}

// kamajiScaled holds one document per Kubernetes provider on which a node group was ever set to autoscale, and one
// (kamajiGPUMark) per provider on which one ever had GPUs. Not the
// clusters' rows alone: a sync that began before an edit can write an older row back.
func kamajiScaled(db *pgdoc.DB) *pgdoc.Store { return db.C("kamajiAutoscale") }

func kamajiGPUMark(serviceID string) string { return serviceID + "/gpus" }

// kamajiMarkScaled records serviceID there. A create and an edit call it under the place lock, right before they write a
// group that autoscales or has GPUs. Nothing takes the mark away: an autoscaler stays with its cluster.
func (h *Handler) kamajiMarkScaled(ctx context.Context, serviceID string, groups []kamaji.NodeGroup) error {
	for _, mark := range []struct {
		id string
		is func(kamaji.NodeGroup) bool
	}{
		{serviceID, autoscales},
		{kamajiGPUMark(serviceID), func(g kamaji.NodeGroup) bool { return g.GPUs != nil }},
	} {
		if !slices.ContainsFunc(groups, mark.is) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := kamajiScaled(h.cloud.DB()).Upsert(ctx, mark.id, pgdoc.M{"_id": mark.id}); err != nil {
			return err
		}
	}
	return nil
}

// kamajiEverScaled reads the providers kamajiMarkScaled recorded. In a transaction the table must exist (Ensure).
func (h *Handler) kamajiEverScaled(ctx context.Context) (map[string]bool, error) {
	var marks []pgdoc.M
	if err := kamajiScaled(h.cloud.DB()).Find(ctx, nil, &marks); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, m := range marks {
		id, _ := m["_id"].(string)
		out[id] = true
	}
	return out, nil
}

// PendingVMs is pve.Service.PendingVMs for compute: the workers of the clusters on it that have no VM yet, those that the
// maximum of an autoscaled group holds the room for among them (kamajiPendingWorkers), and the servers that are placed and
// not built (pveQueuedServers).
func (h *Handler) PendingVMs(ctx context.Context, compute *externalservice.ExternalService) (func(vms []pve.ClusterResource) []pve.ClusterResource, error) {
	clusters, err := h.kamajiClustersOn(ctx, compute, "")
	if err != nil {
		return nil, fmt.Errorf("the clusters on this provider: %w", err)
	}
	queued, err := h.pveQueuedServers(ctx, compute)
	if err != nil {
		return nil, err
	}
	return func(vms []pve.ClusterResource) []pve.ClusterResource {
		workers, _ := kamajiPendingWorkers(clusters, vms, compute.PVERegion(), "")
		return append(workers, queued(vms)...)
	}, nil
}

// kamajiReadTimeout bounds a read of the management cluster for a request that is not about a cluster.
const kamajiReadTimeout = 10 * time.Second

// kamajiReads are the management clusters a request has read under the place lock (kamajiReadOnce), by provider.
type kamajiReads map[string]kamajiRead

type kamajiRead struct {
	clusters []kamaji.ClusterValues
	err      error
}

type kamajiReadsKey struct{}

// kamajiReadOnce lets the quota check and the placement of one request share what kamajiLiveClusters reads, so that a
// management cluster that does not answer is waited for once. Only for a request that holds the place lock, and until it
// writes: the values of the clusters do not change under it, so a read before the project's rows is as good as one after.
func kamajiReadOnce(ctx context.Context) context.Context {
	return context.WithValue(ctx, kamajiReadsKey{}, kamajiReads{})
}

// kamajiLiveClusters reads the values and the live sizes of a Kubernetes provider's clusters.
func (h *Handler) kamajiLiveClusters(ctx context.Context, es *externalservice.ExternalService) (clusters []kamaji.ClusterValues, err error) {
	if reads, ok := ctx.Value(kamajiReadsKey{}).(kamajiReads); ok {
		if r, read := reads[es.ID]; read {
			return r.clusters, r.err
		}
		defer func() { reads[es.ID] = kamajiRead{clusters, err} }()
	}
	ctx, cancel := context.WithTimeout(ctx, kamajiReadTimeout)
	defer cancel()
	ks, err := h.kamajiFor(es)
	if err != nil {
		return nil, err
	}
	marks, err := h.kamajiEverScaled(ctx)
	if err != nil {
		return nil, err
	}
	if clusters, err = ks.ListClusterValues(ctx); err == nil {
		err = ks.ReadLive(ctx, clusters, marks[kamajiGPUMark(es.ID)])
	}
	return clusters, err
}

// PlaceLock serializes, on one compute provider, every decision that gives a node's room to somebody, from the read of
// what is free to the write that others count: a cluster's create and edit (its Application), a server's node (its quota
// reservation, pvePlaced), a protected server's second node (its replication job) and what a platform run holds for its
// autoscaled groups (config.reservedPlatformMemory). Whoever holds it reads the provider again, for what a run holds.
// acquired is false when another holder kept it busy. Without a lock store (tools, tests) nothing is locked.
func (h *Handler) PlaceLock(ctx context.Context, computeID string) (release func(), acquired bool, err error) {
	_, release, acquired, err = h.PlaceLockWork(ctx, computeID)
	return release, acquired, err
}

// PlaceLockWork is PlaceLock with a context for the work, which ends when the lock is lost (lock.ShedLock.HoldWork).
func (h *Handler) PlaceLockWork(ctx context.Context, computeID string) (work context.Context, release func(), acquired bool, err error) {
	if h.sdnLock == nil {
		return ctx, func() {}, true, nil
	}
	return h.sdnLock.HoldWork(ctx, "k8s-place-"+computeID, placeLockLease, placeLockWait)
}

// kamajiPlaceLock is PlaceLock for a request. For a cluster it also covers the quota: the sibling clusters' values are
// read under it, so a check counts what the request before it asked for.
func (h *Handler) kamajiPlaceLock(ctx context.Context, computeID string) (func(), error) {
	_, release, err := h.placeLockRequest(ctx, computeID)
	return release, err
}

func (h *Handler) placeLockRequest(ctx context.Context, computeID string) (context.Context, func(), error) {
	work, release, ok, err := h.PlaceLockWork(ctx, computeID)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, httpx.NewError(http.StatusConflict, http.StatusConflict, "Another change is being placed on this provider. Try again in a moment.")
	}
	return work, release, nil
}

// placeLockFresh is kamajiPlaceLock with the provider read again: now is es as it is under the lock (which cards go to
// servers), and the memory that a platform run holds on it goes into ps. What is done under the lock goes by work, which
// ends when the lock is lost.
func (h *Handler) placeLockFresh(ctx context.Context, es *externalservice.ExternalService, ps *pve.Service) (work context.Context, now *externalservice.ExternalService, release func(), err error) {
	work, release, err = h.placeLockRequest(ctx, es.ID)
	if err != nil || h.esSvc == nil {
		return work, es, release, err
	}
	if now, err = h.esSvc.Get(work, es.ID); err != nil {
		release()
		return nil, nil, nil, err
	}
	ps.ReservedPlatformMemory = now.PVEConfig().ReservedPlatformMemory
	return work, now, release, nil
}

// kamajiLive answers how many machines each node group runs per node, may be scaled to and has not Ready, from one list of
// its objects (kamaji.Service.LiveReplicas).
type kamajiLive func() (now, most, unready map[string]map[string]int, err error)

// kamajiPlacer is what a values patch of an existing cluster reads to place its node groups. Every read is a func, so
// a patch that places nothing reads nothing, and the tests put a site in their place.
type kamajiPlacer struct {
	clusterID string
	// unready counts, per group and node, the replicas that are asked for and not ready (nil when unknown).
	unready func() map[string]map[string]int
	// built is kamaji.Service.BuiltTemplates, nil when it could not be read. Read when a group's image may have to change.
	built func() map[string]bool
	// snapshot reads the compute provider for the storage the cluster's worker disks go to.
	snapshot func(storage string) (*kamajiCapacity, *httpx.HTTPError)
	// oneNode is kamajiOneNode for the bridge of the cluster's network; nil: no.
	oneNode func(bridge string) (bool, error)
	// vms reads live templates without asking for a capacity snapshot.
	vms func() ([]pve.ClusterResource, error)
	// freeMem is each node's free memory, for the scale-down order; nil when it could not be read.
	freeMem func() map[string]int64
	// live is kamaji.Service.LiveReplicas, read when a group autoscales or a node returns into a fixed group's image.
	live kamajiLive
	// quota checks the project's quota for the node groups as they are about to be written.
	quota func(groups []kamaji.NodeGroup) error
	// chartPin is the provider's chart for new clusters: what a platform update would bring this cluster to.
	chartPin string
	// driverImage is kamajiDriverImageNow for a version, read when a cluster with GPUs is upgraded.
	driverImage func(d kamaji.ClusterDefaults, version string) (string, error)
}

// The chart labels a MachineDeployment <cluster>-<group>-<node> for every image pin, even one with zero replicas.
func kamajiGroupLabels(clusterID string, rendered []any) error {
	for _, g := range kamaji.GroupPlacements(map[string]any{"nodeGroups": rendered}) {
		limit := 63
		for _, node := range g.Nodes() {
			limit = min(limit, 63-len(clusterID)-len(node)-2)
		}
		if limit < 3 {
			return httpx.BadRequest(fmt.Sprintf("node group %q: an image host name is too long for a Kubernetes label. Contact the operator", g.Name))
		}
		if len(g.Name) > limit {
			return httpx.BadRequest(fmt.Sprintf("node group %q: use at most %d characters so the cluster, group and image host fit in a Kubernetes label", g.Name, limit))
		}
	}
	return nil
}

// edit runs inside a values patch, after the node groups are rendered and their images settled: on a cluster whose
// own chart reads machinePlacement it places rendered against prev, the groups the live values held. On an older
// chart it writes no machinePlacement and checks new and larger disks and moves on the even split (kamajiCheckOldChartMove).
//
// The shares of a maximum are never below what runs, so a group may be written larger than the request asked for: after
// a lower maximum, and after a fixed size that ArgoCD has not applied yet. Only here is that number known, so the cap on
// the workers of a cluster and the quota are asked for it again. An edit that adds nothing to what the values held
// passes the cap.
func (p kamajiPlacer) edit(chartVersion, version string, prev []kamaji.GroupPlacement, values map[string]any, rendered []any) error {
	if err := kamajiGroupLabels(p.clusterID, rendered); err != nil {
		return err
	}
	if !kamaji.ChartHasPlacement(chartVersion) {
		storage := digAnyStr(values, "proxmox", "storage")
		next := kamaji.GroupPlacements(map[string]any{"nodeGroups": rendered})
		if len(next) != len(rendered) {
			return fmt.Errorf("kamaji: %d node groups rendered, %d read back", len(rendered), len(next))
		}
		if herr := kamajiCheckOldChartMove(prev, next, func() (*kamajiCapacity, *httpx.HTTPError) {
			if p.snapshot == nil {
				return nil, errPVEUnavailable
			}
			return p.snapshot(storage)
		}); herr != nil {
			return herr
		}
		return nil
	}
	storage := digAnyStr(values, "proxmox", "storage")
	groups := map[string]any{"nodeGroups": rendered}
	asked := kamaji.GroupPlacements(groups)
	var oneNode func() (bool, error)
	if p.oneNode != nil {
		oneNode = func() (bool, error) { return p.oneNode(digAnyStr(values, "proxmox", "network", "bridge")) }
	}
	if err := kamajiApplyPlacement(prev, rendered, func() (*kamajiCapacity, *httpx.HTTPError) { return p.snapshot(storage) }, p.unready(), p.freeMem, p.live, oneNode, p.checkClone(values, rendered, chartVersion, version)); err != nil {
		return err
	}
	held, total, more := 0, 0, false
	for _, g := range prev {
		held += g.Most()
	}
	for i, g := range kamaji.GroupPlacements(groups) {
		total += g.Most()
		more = more || g.Most() > asked[i].Most()
	}
	if total > max(kamajiMaxWorkers, held) {
		return httpx.BadRequest(fmt.Sprintf("A cluster holds at most %d workers, and this change would make it up to %d: a lower maximum removes no node at once. "+
			"Wait until the nodes above it have left, or ask for fewer.", kamajiMaxWorkers, total))
	}
	if !more {
		return nil
	}
	return p.quota(kamajiValueGroups(groups))
}

// checkClone checks live inventory even when no new space needs to be placed: a rollout can replace the same
// number of workers, and raising the minimum of an autoscaled group can use space the group already holds.
func (p kamajiPlacer) checkClone(values map[string]any, rendered []any, chartVersion, version string) kamajiCheckClone {
	if p.vms == nil {
		return nil
	}
	index := func(groups []any) map[string]map[string]any {
		out := make(map[string]map[string]any, len(groups))
		for _, raw := range groups {
			g, _ := raw.(map[string]any)
			out[digAnyStr(g, "name")] = g
		}
		return out
	}
	current, _ := values["nodeGroups"].([]any)
	before, after := index(current), index(rendered)
	workerVersion := func(group map[string]any, node, fallback string) string {
		if kamaji.ChartHasRollOrder(chartVersion) {
			fallback = cmp.Or(digAnyStr(group, "kubernetesVersions", node), fallback)
		}
		return strings.TrimPrefix(fallback, "v")
	}
	currentVersion := digAnyStr(values, "kubernetesVersion")
	readVMs := sync.OnceValues(p.vms)
	return func(node string, old, next kamaji.GroupPlacement, running int, oneNode func() (bool, error)) error {
		if next.Limit() == 0 {
			return nil
		}
		vmid := kamaji.ImageTemplates(next.Image)[node]
		a, b := before[next.Name], after[next.Name]
		target := workerVersion(b, node, version)
		oldVMID := kamaji.ImageTemplates(old.Image)[node]
		roll := target != workerVersion(a, node, currentVersion) || vmid != oldVMID ||
			old.Cores != next.Cores || old.MemoryMiB != next.MemoryMiB || old.DiskGiB != next.DiskGiB || old.GPUs != next.GPUs
		// These group values feed the chart's worker infrastructure or bootstrap template.
		for _, key := range []string{"machineTags", "nodeLabels", "taints", "pool", "dnsServers", "addresses"} {
			roll = roll || !reflect.DeepEqual(a[key], b[key])
		}
		have := max(old.Count, running)
		if old.Autoscale && !next.Autoscale {
			have = running // the old minimum may not have been reached
		}
		if !roll && next.Count <= have && next.Limit() <= max(old.Limit(), running) {
			return nil
		}
		one, zoneErr := oneNode()
		if !one && zoneErr == nil {
			return nil
		}
		if vmid != 0 {
			vms, err := readVMs()
			if err != nil {
				return errPVEUnavailable.WithCause(err)
			}
			if herr := kamaji.CheckWorkerNode(vms, node); herr != nil {
				return herr
			}
			// A working clone on the existing node does not depend on knowing the zone.
			if kamaji.WorkerTemplatePresent(vms, node, vmid) {
				return nil
			}
		}
		if zoneErr != nil {
			return errPVEUnavailable.WithCause(zoneErr)
		}
		retained := a != nil && version == currentVersion && vmid == oldVMID && digAnyStr(a, "imageVariant") == digAnyStr(b, "imageVariant")
		return kamaji.MissingWorkerTemplate(next.Name, target, retained)
	}
}

// kamajiPlacer wires the placement reads of one cluster to the management cluster and the compute provider.
func (h *Handler) kamajiPlacer(ctx context.Context, ks *kamaji.Service, compute *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource) kamajiPlacer {
	clusterID := cr.ExternalID
	return kamajiPlacer{
		clusterID: clusterID,
		quota: func(groups []kamaji.NodeGroup) error {
			clusters, err := kamajiQuotaClusters(ctx, ks, pveQuotaLimits(proj, compute))
			if err != nil {
				return err
			}
			return h.kamajiEnforceQuota(ctx, proj, compute, ks.Config().Defaults, ks, clusters, clusterID, groups, nodeGroupsFromCache(cr), nodeGroupsWanted(cr))
		},
		live: func() (now, most, unready map[string]map[string]int, err error) {
			return ks.LiveReplicas(ctx, proj.ID, clusterID)
		},
		unready: func() map[string]map[string]int {
			unready, err := ks.UnreadyReplicas(ctx, proj.ID, clusterID)
			if err != nil {
				slog.Warn("kamaji: MachineDeployments not read, scale-down goes by replica count", "cluster", clusterID, "err", err)
			}
			return unready
		},
		built: sync.OnceValue(func() map[string]bool {
			built, err := ks.BuiltTemplates(ctx, proj.ID, clusterID)
			if err != nil {
				slog.Warn("kamaji: Machines not read, the node groups keep their images", "cluster", clusterID, "err", err)
			}
			return built
		}),
		snapshot: func(storage string) (*kamajiCapacity, *httpx.HTTPError) {
			return h.kamajiSnapshot(ctx, ks, compute, storage)
		},
		oneNode: func(bridge string) (bool, error) { return h.kamajiOneNode(ctx, compute, bridge) },
		vms: func() ([]pve.ClusterResource, error) {
			ps, err := h.pveFor(compute)
			if err != nil {
				return nil, err
			}
			return ps.C.ClusterResources(ctx, "vm")
		},
		driverImage: func(d kamaji.ClusterDefaults, version string) (string, error) {
			return h.kamajiDriverImageNow(ctx, compute, d, version)
		},
		// Best effort: a scale-down must work while Proxmox does not answer.
		freeMem: func() map[string]int64 {
			ps, err := h.pveFor(compute)
			if err != nil {
				return nil
			}
			nodes, nerr := ps.C.Nodes(ctx)
			vms, verr := ps.C.ClusterResources(ctx, "vm")
			if nerr != nil || verr != nil {
				slog.Warn("kamaji: Proxmox not read, scale-down goes without free memory", "cluster", clusterID)
				return nil
			}
			return (&kamajiCapacity{nodes: nodes, vms: vms}).freeMem()
		},
	}
}

// kamajiUpgradeValues is the values patch of UPGRADE: one minor at a time, every group's image rotated to the new
// version's, and the workers on a node that has no image of it placed again.
func kamajiUpgradeValues(values map[string]any, chartVersion, version string, d kamaji.ClusterDefaults, p kamajiPlacer) error {
	current, _ := values["kubernetesVersion"].(string)
	// One minor at a time, never backwards (plan §3.4) — validated against the live
	// values, not the cache, so a stale sync can't let a bad jump through.
	if err := kamaji.ValidateUpgradePath(current, version); err != nil {
		return httpx.BadRequest(err.Error())
	}
	prevPlaced := kamaji.GroupPlacements(values)
	// Node images follow the curated version→image matrix: rotate every group to the new
	// version's image (a MachineDeployment template rotation = CAPI rolling replace). A
	// group with an image VARIANT stays on that variant — resolved against the target
	// version, and the upgrade is refused when the variant has no image there, because
	// silently rolling a GPU pool onto the plain image is a broken pool with extra steps.
	if len(kamaji.GPUNodeGroups(values)) > 0 {
		image, err := p.driverImage(d, version)
		if err != nil {
			return err
		}
		for _, g := range prevPlaced {
			if g.GPUs.Count == 0 {
				continue
			}
			if err := kamajiGPUsStay(g, image, version); err != nil {
				return err
			}
		}
		d = d.WithImage(gpuImageVariant, version, image)
	}
	currentGroups, _ := values["nodeGroups"].([]any)
	rendered := slices.Clone(currentGroups)
	for i, raw := range rendered {
		if group, ok := raw.(map[string]any); ok {
			rendered[i] = maps.Clone(group)
		}
	}
	if err := rotateNodeGroupImages(map[string]any{"nodeGroups": rendered}, d, version); err != nil {
		return err
	}
	// Workers on a node without the new image are placed again; the rest stay where they are.
	if err := p.edit(chartVersion, version, prevPlaced, values, rendered); err != nil {
		return err
	}
	values["kubernetesVersion"], values["nodeGroups"] = version, rendered
	return nil
}

// kamajiSetGroupsValues is the values patch of SET_NODE_GROUPS.
func kamajiSetGroupsValues(values map[string]any, chartVersion string, groups []kamaji.NodeGroup, d kamaji.ClusterDefaults, p kamajiPlacer) error {
	if slices.ContainsFunc(groups, autoscales) && !kamaji.ChartHasAutoscale(chartVersion) {
		if !kamaji.ChartHasAutoscale(p.chartPin) {
			return errAutoscaleProviderChart
		}
		return errAutoscaleClusterChart
	}
	// Asked before too (kamajiSettleGPUs), but a platform update can bring the cluster to an older chart of the provider meanwhile.
	if len(kamajiGPUMappings(groups)) > 0 && !kamaji.ChartHasGPUs(chartVersion) {
		return errKamajiGPUChart(p.chartPin)
	}
	version, _ := values["kubernetesVersion"].(string)
	prevFlavor, prevImage, prevVariant := prevGroupIndex(values)
	prevPlaced := kamaji.GroupPlacements(values)
	// Flavor allowlist applies to NEW or flavor-CHANGED groups only — an admin narrowing
	// the allowlist must not brick resizes of groups that already run a since-removed
	// flavor.
	if len(d.Flavors) > 0 {
		for _, ng := range groups {
			if prevFlavor[ng.Name] == ng.FlavorID {
				continue
			}
			if !slices.Contains(d.Flavors, ng.FlavorID) {
				return httpx.BadRequest(fmt.Sprintf("node group %q: flavor %q is not offered by this provider", ng.Name, ng.FlavorID))
			}
		}
	}
	rendered := kamaji.NodeGroupValues(d, version, groups)
	if err := applyNodeGroupImages(rendered, prevImage, prevVariant, version, kamaji.ChartHasPlacement(chartVersion), p.built); err != nil {
		return err
	}
	// Placement is decided here, from the live values and not the cached row: existing workers stay where
	// they are, only the difference is placed or removed.
	if err := p.edit(chartVersion, version, prevPlaced, values, rendered); err != nil {
		return err
	}
	values["nodeGroups"] = rendered
	kamaji.EnableAutoscaler(values)
	kamaji.SettleAnnouncers(values, nil)
	return nil
}

// autoscales reports whether a requested node group autoscales.
func autoscales(ng kamaji.NodeGroup) bool { return ng.Autoscale }
