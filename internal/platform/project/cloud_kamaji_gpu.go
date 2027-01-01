package project

// cloud_kamaji_gpu.go: node groups whose nodes have GPUs.
//
// The customer picks a flavor with a GPU. The portal decides the rest when the group is made: the mapping of Proxmox with the
// cards for Kubernetes (pve.GPUPools), the node image with NVIDIA's driver, the tags, the taint. All of it is written into the
// cluster's values and kept from there (kamaji.GPUNodeGroups), because a change of any of it replaces nodes, the old one
// first: an operator who gives a flavor a second card, or a model another mapping, changes what new groups get and no node
// that works.
//
// So only what is new is judged: a group that is made, or more cards for one that is there. An edit of another group, a smaller
// group and an upgrade pass with every card in use, and with any switch off.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	gpuImageVariant = "nvidia"             // the image variant of every node group with GPUs
	gpuImageOS      = "ubuntu-2604-nvidia" // the OS name of its node templates: the driver, the toolkit and containerd's runtime are inside
)

func gpuConflict(format string, args ...any) *httpx.HTTPError {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(format, args...))
}

// kamajiTarget is the cluster that a request about node groups is judged against: as it runs, or the one about to be made.
type kamajiTarget struct {
	ks                 *kamaji.Service
	id, version, chart string
	values             map[string]any // its live chart values, nil for one about to be made
}

// grown are the node groups with GPUs that the cluster has and that groups ask more nodes for: a higher count or maximum than the
// one that is set, also where more nodes still run because a lower maximum has not made them leave yet.
func (c kamajiTarget) grown(groups []kamaji.NodeGroup) []*kamaji.NodeGroup {
	var out []*kamaji.NodeGroup
	for _, live := range kamaji.GroupPlacements(c.values) {
		if i := slices.IndexFunc(groups, func(g kamaji.NodeGroup) bool { return g.Name == live.Name }); live.GPUs.Count > 0 && i >= 0 && groups[i].Most() > live.Limit() {
			out = append(out, &groups[i])
		}
	}
	return out
}

// growsNodes reports whether groups, filled in, ask for a node group that the cluster does not have, for more nodes in one
// than it is set to, or for larger ones.
func (c kamajiTarget) growsNodes(groups []kamaji.NodeGroup) bool {
	live := kamaji.GroupPlacements(c.values)
	return slices.ContainsFunc(groups, func(g kamaji.NodeGroup) bool {
		i := slices.IndexFunc(live, func(p kamaji.GroupPlacement) bool { return p.Name == g.Name })
		return i < 0 || g.Most() > live[i].Limit() || g.Cores > live[i].Cores || g.MemoryMiB > live[i].MemoryMiB ||
			live[i].DiskGiB > 0 && g.RootVolumeGiB > live[i].DiskGiB
	})
}

// kamajiKeepGPUs fills in a node group with GPUs that the cluster has, from its live values; its image stays where the values are
// written (applyNodeGroupImages). Only another disk is the customer's to ask for, and replaces the nodes as in every group.
func kamajiKeepGPUs(ng *kamaji.NodeGroup, live kamaji.NodeGroup) error {
	if ng.FlavorID != live.FlavorID {
		return errKamajiGPUFlavor(ng.Name)
	}
	ng.Cores, ng.MemoryMiB, ng.Tags, ng.ImageVariant, ng.GPUs = live.Cores, live.MemoryMiB, live.Tags, live.ImageVariant, live.GPUs
	ng.RootVolumeGiB = cmp.Or(ng.RootVolumeGiB, live.RootVolumeGiB)
	return nil
}

// errKamajiGPUChart is why a cluster gets no node group with GPUs on an older chart, which ignores the cards. pin is the chart of
// the provider, what a platform update brings the cluster to.
func errKamajiGPUChart(pin string) error {
	if kamaji.ChartHasGPUs(pin) {
		return gpuConflict("Node groups with GPUs need a newer platform version of this cluster. Apply the platform update on the cluster page, then add the node group.")
	}
	return gpuConflict("Node groups with GPUs need platform version %s, and this Kubernetes service offers %s. Contact the operator.", kamaji.GPUChartVersion, pin)
}

// errKamajiGPUFlavor: nodes that stay where they are would not be placed again, so nothing would look whether their host has
// the cards, and with the old node deleted first a working one would be gone before that shows.
func errKamajiGPUFlavor(group string) error {
	return gpuConflict("Node group %q: a node group cannot change its flavor from or to one with a GPU. Make a new node group, and remove this one when its work has moved.", group)
}

// kamajiSettleGPUs decides what the portal chooses for the node groups of fresh, the ones with GPUs among groups that are new,
// and refuses them where the site, the cluster or the model cannot have such a group. It asks Proxmox for the mapping and the
// node image. What the operator offers, and whether GeForce cards are among it, is asked for more nodes of a group that is there
// too, as it is now and not as the request found it before it waited for the place lock. Which cards are free is asked when the
// nodes are placed (kamajiCapacity.placeNew), the quota by kamajiHoldGPUs.
func (h *Handler) kamajiSettleGPUs(ctx context.Context, compute *externalservice.ExternalService, d kamaji.ClusterDefaults, c kamajiTarget, groups []kamaji.NodeGroup, fresh []*kamaji.NodeGroup) error {
	ordinary := slices.ContainsFunc(groups, func(g kamaji.NodeGroup) bool { return g.GPUs == nil })
	if !ordinary && slices.ContainsFunc(groups, func(g kamaji.NodeGroup) bool { return g.GPUs.Taint }) {
		return gpuConflict("The cluster's DNS and add-ons need a node group without GPUs: its GPU nodes only take pods that ask for a GPU. Keep one, or remove the GPU node groups too.")
	}
	more := slices.Concat(fresh, c.grown(groups))
	if len(more) == 0 {
		return nil
	}
	geForce, err := h.kamajiGPUOffer(ctx, c.ks.ServiceID(), compute.ID)
	if err != nil {
		return err
	}
	if len(fresh) > 0 {
		if err := h.kamajiFreshGPUs(ctx, compute, d, c, ordinary, fresh); err != nil {
			return err
		}
	}
	if !geForce {
		if err := h.kamajiNoGeForce(ctx, compute, more); err != nil {
			return err
		}
	}
	if len(fresh) > 0 {
		image, err := h.kamajiDriverImageNow(ctx, compute, d, c.version)
		if err != nil {
			return err
		}
		for _, ng := range fresh {
			ng.ImageVariant, ng.ImageID = gpuImageVariant, image
		}
	}
	return nil
}

// Check the GPU offer and read the GeForce switch in one snapshot after taking the placement lock.
// Separate reads could see both open even if the operator closed one before opening the other.
func (h *Handler) kamajiGPUOffer(ctx context.Context, kubernetesID, computeID string) (geForce bool, err error) {
	rows, err := h.esSvc.List(ctx)
	if err != nil {
		return false, err
	}
	var kubernetes *externalservice.ExternalService
	for i := range rows {
		switch rows[i].ID {
		case kubernetesID:
			kubernetes = &rows[i]
		case computeID:
			geForce = rows[i].PVENvidiaGeForce()
		}
	}
	return geForce, requireOffer(kubernetes, externalservice.OfferKubernetesGPUs)
}

// kamajiFreshGPUs is the part of kamajiSettleGPUs that is about new groups alone. ordinary: the cluster has a group without GPUs.
func (h *Handler) kamajiFreshGPUs(ctx context.Context, compute *externalservice.ExternalService, d kamaji.ClusterDefaults, c kamajiTarget, ordinary bool, fresh []*kamaji.NodeGroup) error {
	// The operator's switch alone is not enough: an older provider makes the nodes without their GPUs, and nobody would be told.
	attached := false
	if h.nodesGetGPUs != nil {
		var err error
		if attached, err = h.nodesGetGPUs(ctx, d.PlatformInstallationID); err != nil {
			return err
		}
	}
	switch {
	case d.Shared != nil:
		return gpuConflict("Node groups with GPUs are not available on this Kubernetes service: its clusters share their worker network.")
	case !attached:
		return gpuConflict("Node groups with GPUs are not available on this Kubernetes service yet. Ask the operator to update its Proxmox provider for Cluster API " +
			"to v0.9.2-pc.5 or later: an older one makes the nodes without their GPUs.")
	case !d.GPUNodeGroups:
		return gpuConflict("Node groups with GPUs are not turned on for this Kubernetes service. Ask the operator to set config.cluster.gpuNodeGroups.")
	case !kamaji.ChartHasGPUs(c.chart):
		return errKamajiGPUChart(c.ks.Config().ChartVersion)
	}
	ps, err := h.pveFor(compute)
	if err != nil {
		return errPVEUnavailable
	}
	for _, ng := range fresh {
		if !strings.HasPrefix(ng.GPUs.Model, "nvidia-") {
			return gpuConflict("Node group %q: %s GPUs are not available for node groups, only NVIDIA ones are. Choose another flavor.", ng.Name, ng.GPUs.Model)
		}
		if ng.GPUs.Mapping, err = ps.KubernetesGPUMapping(ctx, ng.GPUs.Model, compute.PVEKubernetesGPUAliasOf); err != nil {
			return upstreamErr(computeBackend, err)
		}
		if ng.GPUs.Mapping == "" {
			return gpuConflict("Node group %q: this site has no %s GPUs for Kubernetes nodes. Choose another flavor, or ask the operator to set cards apart for them.", ng.Name, ng.GPUs.Model)
		}
		if err := ng.GPUs.Validate(); err != nil {
			return gpuConflict("Node group %q: %v. Contact the operator.", ng.Name, err)
		}
		ng.GPUs.Taint = ordinary
	}
	return nil
}

// kamajiNoGeForce refuses cards of NVIDIA's GeForce line for the groups, where the operator has not turned them on: every node of
// such a group runs NVIDIA's driver, and its licence for GeForce software is about cards that one owns. A card is one by the name
// that its Proxmox node has for it, or for want of a name. A node that does not answer is left out while another one has cards of
// the mapping.
func (h *Handler) kamajiNoGeForce(ctx context.Context, compute *externalservice.ExternalService, groups []*kamaji.NodeGroup) error {
	ps, err := h.pveFor(compute)
	if err != nil {
		return errPVEUnavailable
	}
	seen := map[string]bool{}
	for _, ng := range groups {
		if seen[ng.GPUs.Mapping] {
			continue
		}
		seen[ng.GPUs.Mapping] = true
		cards, err := ps.DriverCards(ctx, []string{ng.GPUs.Mapping}, "", true)
		switch {
		case err != nil:
			return upstreamErr(computeBackend, err)
		case len(cards.GeForce) > 0:
			return gpuConflict("Node group %q gets no %s GPUs: the operator of this site has not turned on the driver image for GeForce cards. Make a node group with another GPU model, or contact the operator.", ng.Name, ng.GPUs.Model).
				WithCause(fmt.Errorf("config.nvidiaDriver.geforce is off, and by their names, or for want of one, these are GeForce cards: %s", strings.Join(cards.GeForce, ", ")))
		case len(cards.Other) == 0 && len(cards.Silent) > 0:
			return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable,
				fmt.Sprintf("Node group %q: the hosts of the %s GPUs do not answer, so it cannot be checked whether they may be used. Try again later.", ng.Name, ng.GPUs.Model)).
				WithCause(fmt.Errorf("no answer from %s", strings.Join(cards.Silent, ", ")))
		}
	}
	return nil
}

// KamajiDriverImage is the node image with the NVIDIA driver for a Kubernetes version, "<node>=<template>,…": the line the
// operator wrote on the provider (config.cluster.imageVariants.nvidia), which is his pin and his way back from a bad driver,
// else the newest published template of each node. It is found when it is needed and stored nowhere but in the cluster that
// gets it. The pin is looked at too: a template that is gone, or one without the driver, gives nodes whose cards no pod gets.
// rows are the VMs of Proxmox.
func KamajiDriverImage(rows []pve.ClusterResource, d kamaji.ClusterDefaults, version string) (string, error) {
	line := d.ImageFor(version, gpuImageVariant)
	if line == "" {
		if line = templateupdates.KubernetesVersionsValue(rows, gpuImageOS, version); line == "" {
			return "", gpuConflict("The node image with the NVIDIA driver for Kubernetes %s is not ready on this site. Ask the operator to make it.", version)
		}
		return line, nil
	}
	for pin := range strings.SplitSeq(line, ",") {
		if !slices.ContainsFunc(rows, func(r pve.ClusterResource) bool {
			return pin == fmt.Sprintf("%s=%d", r.Node, r.VMID) && templateupdates.ServesKubernetes(r, gpuImageOS, version)
		}) {
			return "", gpuConflict("The node image with the NVIDIA driver that the operator chose for Kubernetes %s cannot be used. Contact the operator.", version).
				WithCause(fmt.Errorf("config.cluster.imageVariants.%s names %q for %s, and that is no published template of %s for this version, in the pool %s and with its tags",
					gpuImageVariant, pin, version, gpuImageOS, pve.TemplatePool))
		}
	}
	return line, nil
}

// kamajiImagesKey carries what kamajiDriverImageNow holds for a request.
type kamajiImagesKey struct{}

// kamajiImagesWait is how long a request waits for a delete or another assignment of a node image.
const kamajiImagesWait = 10 * time.Second

// kamajiHoldImages holds the node image lock from the first driver image lookup through the write of the cluster values.
// Changes that do not pick a driver image never take the lock.
func kamajiHoldImages(ctx context.Context) (held context.Context, release func()) {
	var unlock func()
	return context.WithValue(ctx, kamajiImagesKey{}, &unlock), func() {
		if unlock != nil {
			unlock()
		}
	}
}

// Read Proxmox after taking the lock: a concurrent delete may just have removed the image.
func (h *Handler) kamajiDriverImageNow(ctx context.Context, compute *externalservice.ExternalService, d kamaji.ClusterDefaults, version string) (string, error) {
	ps, err := h.pveFor(compute)
	if err != nil {
		return "", errPVEUnavailable
	}
	if unlock, ok := ctx.Value(kamajiImagesKey{}).(*func()); ok && *unlock == nil {
		wait, cancel := context.WithTimeout(ctx, kamajiImagesWait)
		defer cancel()
		release, err := templateupdates.HoldNvidiaNodeImages(wait, h.cloud.DB(), version)
		if errors.Is(err, context.DeadlineExceeded) {
			return "", gpuConflict("An image with the NVIDIA driver is being assigned or deleted. Try again in a minute.")
		}
		if err != nil {
			return "", err
		}
		*unlock = release
	}
	rows, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		return "", errPVEUnavailable.WithCause(err)
	}
	image, err := KamajiDriverImage(rows, d, version)
	if err != nil {
		return "", err
	}
	// Cluster inventory can lag even after a successful destroy. Verify every selected pin on its node,
	// including the withdrawal tag written before a destroy whose result may still be unknown.
	pins := kamaji.ImageTemplates(image)
	for _, row := range rows {
		if row.VMID == 0 || pins[row.Node] != row.VMID {
			continue
		}
		cfg, err := ps.C.GetVMConfig(ctx, row.Node, row.VMID)
		row.Tags = cfg.Str("tags")
		if err != nil || cfg.Str("name") != row.Name || cfg.Int("template") != 1 || !templateupdates.ServesKubernetes(row, gpuImageOS, version) {
			return "", gpuConflict("The node image with the NVIDIA driver for Kubernetes %s cannot be used. Check the image and try again.", version).WithCause(err)
		}
	}
	return image, nil
}

// kamajiGPUsStay refuses an image, for the upgrade of a node group with GPUs, that is not on every Proxmox node where the
// group has nodes or holds cards. A node is deleted before the one that takes its card is made, on the same Proxmox node; a plain
// group's nodes may go elsewhere, but here the cards there belong to somebody else.
func kamajiGPUsStay(g kamaji.GroupPlacement, image, version string) error {
	held := kamajiHeld(g, nil)
	for _, node := range slices.Sorted(maps.Keys(held)) {
		if held[node] > 0 && !slices.Contains(kamaji.ImageNodes(image), node) {
			return gpuConflict("Node group %q: the node image with the NVIDIA driver for Kubernetes %s is not on the Proxmox node %s, where the group has its GPUs. Ask the operator to put it there.", g.Name, version, node)
		}
	}
	return nil
}

// kamajiGrantGPUs lets the token of a cluster that is there give machines the cards of the mappings that no node group of it in
// had, its live values, gets cards from. It runs before the groups are written: Cluster API may start with the first node at once.
// Where that write then fails the rows stay: the outcome of a write may not be known, the token is the platform's own, and the
// rows go with it.
func (h *Handler) kamajiGrantGPUs(ctx context.Context, compute *externalservice.ExternalService, clusterID string, had map[string]kamaji.NodeGroup, groups []kamaji.NodeGroup) error {
	granted := kamajiGPUMappings(slices.Collect(maps.Values(had)))
	mappings := slices.DeleteFunc(kamajiGPUMappings(groups), func(id string) bool { return slices.Contains(granted, id) })
	if len(mappings) == 0 {
		return nil
	}
	ps, err := h.pveFor(compute)
	if err != nil {
		return errPVEUnavailable
	}
	if err := ps.C.GrantExistingClusterGPUs(ctx, clusterID, mappings); err != nil {
		if pve.IsForbidden(err) {
			return gpuConflict("The operator must first let the portal give this cluster's Proxmox token the GPUs. The node groups were not changed, and trying again does not help until then.").
				WithCause(fmt.Errorf("grant the cluster token its PCI mappings: %w", err))
		}
		return upstreamErr(computeBackend, err)
	}
	return nil
}

// kamajiGPUMappings are the PCI mappings that the node groups get cards from.
func kamajiGPUMappings(groups []kamaji.NodeGroup) []string {
	var out []string
	for _, g := range groups {
		if g.GPUs != nil && !slices.Contains(out, g.GPUs.Mapping) {
			out = append(out, g.GPUs.Mapping)
		}
	}
	return out
}

// KubernetesGPUHolds are the cards of the nodes that the clusters on compute are to have and that have none yet, those that the
// maximum of an autoscaled group holds among them: for pve.Service.GPUPools, which sees VMs only.
func (h *Handler) KubernetesGPUHolds(ctx context.Context, compute *externalservice.ExternalService) (pve.GPUPending, error) {
	clusters, err := h.kamajiClustersOn(ctx, compute, "")
	if err != nil {
		return nil, err
	}
	return kamajiPendingGPUs(clusters, compute.PVERegion()), nil
}

// kubernetesGPUs reads the provider's GPU cards for Kubernetes nodes with who has them or is to have them (pve.Service.GPUPools).
func (h *Handler) kubernetesGPUs(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, promises func(context.Context) (pve.GPUPending, error)) (pve.GPUPools, error) {
	return ps.GPUPools(ctx, es.PVEKubernetesGPUAliasOf, func(ctx context.Context) ([]pve.GPUHold, error) { return h.GPUHolds(ctx, es) }, promises)
}

// --- quota ---

// gpuQuotaLock makes one step of a check of the project's GPU quota and the record that the next check counts. The place lock is
// one per Proxmox, and GPUs are counted over all of a project's locations. Whoever takes both takes the place lock first.
func (h *Handler) gpuQuotaLock(ctx context.Context, projectID string) (func(), *httpx.HTTPError) {
	_, release, err := h.gpuQuotaWork(ctx, projectID)
	return release, err
}

// PVE and Kamaji share this project-wide lock (including multi-model batches).
// Use its work context for the admission write, not just for the usage read.
func (h *Handler) gpuQuotaWork(ctx context.Context, projectID string) (context.Context, func(), *httpx.HTTPError) {
	if h.sdnLock == nil {
		if h.pveReservations != nil {
			return ctx, nil, errQuotaUsageUnavailable()
		}
		return ctx, func() {}, nil
	}
	work, release, ok, err := h.sdnLock.HoldWork(ctx, "gpu-quota:"+projectID, placeLockLease, placeLockWait)
	if err != nil {
		return ctx, nil, errQuotaUsageUnavailable().WithCause(err)
	}
	if !ok {
		return ctx, nil, gpuConflict("Another request for GPUs in this project is being checked. Try again in a moment.")
	}
	return work, release, nil
}

// gpusUsed is how many GPUs of each model the project has or was promised, in every location: its servers and the nodes of its
// clusters by their rows, the servers being built, the servers going back to a backup or a snapshot and the groups being
// written by their reservations, and what its clusters and physical servers hold without a row (gpusHeld). Of self, a
// cluster's id or the gpuHoldID of a server without the request, only the rows count: what that one asks for is the caller's
// question. For a cluster own repeats them. A read that fails is an error, never a zero.
//
// All of it is read now, also where the request has read the clusters before (kamajiReadOnce): the lock on this quota is another
// than the one those reads go by, and an edit at another location may have ended in between.
func (h *Handler) gpusUsed(ctx context.Context, projectID, self string) (used, own map[string]int, err error) {
	ctx = context.WithValue(ctx, kamajiReadsKey{}, nil)
	used = map[string]int{}
	back := map[string]map[string]int{} // provider and server → what a restore or a rollback gives it
	var claims []PVEReservation
	if h.pveReservations != nil { // before the rows, as in pveHeldAndRows
		now := time.Now().UTC()
		held, err := h.pveReservations.active(ctx, pgdoc.M{"projectId": projectID}, now)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range held {
			if r.GPUCount > 0 {
				claims = append(claims, r)
			}
			server := gpuHoldID(r.ServiceID, strconv.Itoa(r.VMID), "")
			if r.VMID == 0 || server == self || now.Sub(r.CreatedAt) >= pve.RestoreGrace() {
				continue
			}
			for model, n := range r.GPUs { // several requests about one server: it is one of them that it goes back to
				if back[server] == nil {
					back[server] = map[string]int{}
				}
				back[server][model] = max(back[server][model], n)
			}
		}
	}
	if h.cloud == nil {
		return nil, nil, errors.New("GPU usage repository is unavailable")
	}
	rows, err := h.cloud.FindAllByProjectID(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	have, complete := cloud.GPUUsageFromResources(rows)
	if !complete {
		return nil, nil, cloud.ErrGPUUsageIncomplete
	}
	groups, live, err := h.gpusHeld(ctx, projectID, rows, self)
	if err != nil {
		return nil, nil, err
	}
	// A cluster that counts by its live values does not count by the hold of its create too.
	claims = slices.DeleteFunc(claims, func(r PVEReservation) bool {
		return r.ClusterClaim != nil && live[liveCluster{r.ClusterClaim.ServiceID, r.ClusterClaim.ClusterID}]
	})
	missing, err := missingVMGPUs(claims, rows)
	if err != nil {
		return nil, nil, err
	}
	for model, n := range missing {
		used[model] += n
	}
	for _, r := range rows {
		if n := back[gpuHoldID(r.ServiceID, r.ExternalID, "")]; n != nil && r.Type == cloud.TypeServer {
			has, _ := cloud.GPUUsageFromResources([]cloud.CloudResource{r})
			for model, count := range n {
				used[model] += max(0, count-has[model])
			}
		}
	}
	for _, more := range []map[string]int{have, groups} {
		for model, n := range more {
			used[model] += n
		}
	}
	return used, kamajiWorkerGPUs(rows, self), nil
}

// liveCluster is a managed cluster by its provider and its id there.
type liveCluster struct{ serviceID, clusterID string }

// kamajiGPUsHeld is how many GPUs of each model the node groups of the project's clusters may have beyond the nodes with a row:
// a group counts at the most it may have, as in every quota (kamajiClusterDemand). rows are the project's; the cluster self is
// left out. Only a provider on which a node group ever had GPUs is asked (kamajiMarkScaled), so that no other site depends on
// its management cluster for a server with a GPU. counted are the clusters whose live values are in it.
func (h *Handler) kamajiGPUsHeld(ctx context.Context, rows []cloud.CloudResource, self string) (out map[string]int, counted map[liveCluster]bool, err error) {
	out, counted = map[string]int{}, map[liveCluster]bool{}
	clusters := slices.DeleteFunc(slices.Clone(rows), func(r cloud.CloudResource) bool { return r.Type != cloud.TypeKubernetesCluster || r.ExternalID == self })
	if len(clusters) == 0 {
		return out, counted, nil
	}
	marks, err := h.kamajiEverScaled(ctx)
	if err != nil {
		return nil, nil, err
	}
	live := map[string][]kamaji.ClusterValues{}
	for _, r := range clusters {
		if !marks[kamajiGPUMark(r.ServiceID)] {
			continue
		}
		if _, read := live[r.ServiceID]; !read {
			es, err := h.esSvc.Get(ctx, r.ServiceID)
			if errors.Is(err, externalservice.ErrNotFound) {
				continue // the provider is gone, and its autoscalers with it
			}
			if err == nil {
				live[r.ServiceID], err = h.kamajiLiveClusters(ctx, es)
			}
			if err != nil {
				return nil, nil, err
			}
		}
		i := slices.IndexFunc(live[r.ServiceID], func(c kamaji.ClusterValues) bool { return c.ID == r.ExternalID })
		if i < 0 {
			continue // being deleted: its nodes count until they are gone
		}
		counted[liveCluster{r.ServiceID, r.ExternalID}] = true
		there := kamajiWorkerGPUs(rows, r.ExternalID)
		for model, n := range kamajiClusterGPUs(live[r.ServiceID][i]) {
			out[model] += max(0, n-there[model])
		}
	}
	return out, counted, nil
}

// ProjectGPUsHeld is gpusHeld over all of a project, for the operator's view of its quota.
func (h *Handler) ProjectGPUsHeld(ctx context.Context, projectID string) (map[string]int, error) {
	rows, err := h.cloud.FindAllByProjectID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	held, _, err := h.gpusHeld(ctx, projectID, rows, "")
	return held, err
}

// kamajiClusterGPUs is the most GPUs of each model that a cluster's node groups may have: by its values, or by what its
// MachineDeployments still allow where that is more (ReadLive), also those of a group that has left the values.
func kamajiClusterGPUs(c kamaji.ClusterValues) map[string]int {
	out := map[string]int{}
	for _, g := range c.Groups() {
		if g.GPUs.Count > 0 {
			out[g.GPUs.Model] += g.GPUs.Count * max(g.Most(), kamajiDeployedMost(c, g))
		}
	}
	return out
}

// kamajiEditGPUs is, per model, how many GPUs the values of a cluster ask for, and how many its MachineDeployments still allow
// beyond next, the groups an edit asks for, until ArgoCD has applied it or the delete of an object has worked (kamajiUnapplied
// says why an edit asks for these too). A group that this edit removes gives its GPUs back: its objects are deleted right after.
func kamajiEditGPUs(c kamaji.ClusterValues, next []kamaji.NodeGroup) (has, waiting map[string]int) {
	has, waiting = map[string]int{}, map[string]int{}
	inValues := len(kamaji.GroupPlacements(c.Values)) // Groups has them first
	for i, g := range c.Groups() {
		if g.GPUs.Count == 0 {
			continue
		}
		if i < inValues {
			has[g.GPUs.Model] += g.GPUs.Count * g.Most()
		}
		if at := slices.IndexFunc(next, func(n kamaji.NodeGroup) bool { return n.Name == g.Name }); at >= 0 {
			waiting[g.GPUs.Model] += g.GPUs.Count * max(0, kamajiDeployedMost(c, g)-next[at].Most())
		} else if i >= inValues {
			waiting[g.GPUs.Model] += g.GPUs.Count * kamajiDeployedMost(c, g)
		}
	}
	return has, waiting
}

// kamajiWorkerGPUs are the GPUs of the nodes of a cluster that have a row, wherever they run.
func kamajiWorkerGPUs(rows []cloud.CloudResource, clusterID string) map[string]int {
	var workers []cloud.CloudResource
	for _, r := range rows {
		if clusterID != "" {
			workers = append(workers, kamajiWorkerRows([]cloud.CloudResource{r}, r.ServiceID, clusterID, func(string) bool { return false })...)
		}
	}
	out, _ := cloud.GPUUsageFromResources(workers)
	return out
}

// kamajiHoldGPUs checks the project's GPU quota for the node groups of a cluster, one that autoscales at its maximum, and
// holds what they add to its live values until release, never nil, is called: once the values are written, or the request is refused.
// Only a model that the request asks more of is judged, so a cluster over a limit that was lowered can still be edited.
func (h *Handler) kamajiHoldGPUs(ctx context.Context, proj *Project, compute *externalservice.ExternalService, ks *kamaji.Service, clusterID string, groups []kamaji.NodeGroup) (release func(), err error) {
	release = func() {}
	limits := pveQuotaLimits(proj, compute)
	want := map[string]int{}
	for _, g := range groups {
		if g.GPUs == nil {
			continue
		}
		if _, limited := gpuLimitFor(limits, g.GPUs.Model); limited {
			want[g.GPUs.Model] += g.GPUs.Count * g.Most()
		}
	}
	if len(want) == 0 {
		return release, nil
	}
	edited := []kamaji.ClusterValues{{ID: clusterID}}
	if clusterID != "" {
		if edited[0].Values, _, err = ks.LiveValues(ctx, clusterID); err != nil {
			return release, errQuotaUsageUnavailable().WithCause(err)
		}
	}
	have, _ := kamajiEditGPUs(edited[0], groups)
	maps.DeleteFunc(want, func(model string, n int) bool { return n <= have[model] })
	if len(want) == 0 {
		return release, nil
	}
	if clusterID != "" {
		if err := ks.ReadLive(ctx, edited, true); err != nil {
			return release, errQuotaUsageUnavailable().WithCause(err)
		}
	}
	_, waiting := kamajiEditGPUs(edited[0], groups)
	ctx, unlock, herr := h.gpuQuotaWork(ctx, proj.ID)
	if herr != nil {
		return release, herr
	}
	defer unlock()
	used, own, err := h.gpusUsed(ctx, proj.ID, clusterID)
	if err != nil {
		return release, errQuotaUsageUnavailable().WithCause(err)
	}
	for _, model := range slices.Sorted(maps.Keys(want)) {
		limit, _ := gpuLimitFor(limits, model)
		asked := want[model] - have[model]
		if after := used[model] + max(0, want[model]+waiting[model]-own[model]); after > limit {
			return release, errGPUQuota(model, max(0, after-asked), asked, limit)
		}
	}
	if h.pveReservations == nil {
		return release, nil
	}
	now := time.Now().UTC()
	var ids []string
	batch, _ := ctx.Value(gpuCreateKey{}).(*gpuCreateClaims)
	release = func() {
		for _, id := range ids {
			h.pveReservations.release(ctx, id)
		}
	}
	if err := h.pveReservations.col.Ensure(ctx); err != nil {
		return release, errQuotaUsageUnavailable().WithCause(err)
	}
	err = h.pveReservations.col.DB().WithTx(ctx, func(tc context.Context) error {
		for model, n := range want {
			id := pgdoc.NewID()
			r := PVEReservation{ID: id, ServiceID: compute.ID, ProjectID: proj.ID, GPUModel: model, GPUCount: n - have[model], CreatedAt: now, ExpiresAt: now.Add(pveReservationTTL())}
			if batch != nil {
				if clusterID != "" || ks == nil || ks.ServiceID() != batch.owner.ServiceID {
					return errGPUClaim
				}
				r.ClusterClaim = &batch.owner
				if !batch.matches(r) {
					return errGPUClaim
				}
			}
			if _, err := h.pveReservations.col.InsertOne(tc, r); err != nil {
				slog.Error("gpu quota: hold the GPUs of a node group", "project", proj.ID, "cluster", clusterID, "err", err)
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		return release, errQuotaUsageUnavailable().WithCause(err)
	}
	if batch != nil {
		batch.ids = slices.Clone(ids)
	}
	return release, nil
}

func errGPUQuota(model string, used, asked, limit int) *httpx.HTTPError {
	return gpuConflict("GPU quota exceeded for %s: %d in use, %d requested, limit %d", model, used, asked, limit)
}
