package project

// gpucapacity.go — GET /project/{id}/gpu-capacity: per-model GPU capacity of the
// project's Proxmox provider (cluster PCI mappings vs the platform-tagged GPU
// VMs), operator-gated per project (GpuCapacityVisible). Short cache bounds the
// PVE round-trips; cloud failures degrade to a warnings-partial 200.

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const gpuCapacityTTL = 30 * time.Second

type gpuCapacityEntry struct {
	Model     string `json:"model"`
	Available int    `json:"available"`
	Total     int    `json:"total"`
	// MaxPerServer is how many one new server can get: the free cards of a region can be on several hosts.
	// MaxOnOneSocket is the same for a server with gpuSameSocket.
	MaxPerServer   int `json:"maxPerServer"`
	MaxOnOneSocket int `json:"maxOnOneSocket"`
	// Kubernetes is the same for the nodes of clusters, which get other cards than servers do. Absent = the model has none
	// set apart for them.
	Kubernetes *kubernetesGPUCapacity `json:"kubernetes,omitempty"`
}

// kubernetesGPUCapacity is the cards of a model that are set apart for Kubernetes nodes. Those that a cluster is to get are not
// available, the maximum of an autoscaled group included. MaxPerServer is how many one node can get.
type kubernetesGPUCapacity struct {
	Available    int `json:"available"`
	Total        int `json:"total"`
	MaxPerServer int `json:"maxPerServer"`
}

type gpuCapacityResponse struct {
	Visible  bool               `json:"visible"`
	Region   string             `json:"region,omitempty"`
	Capacity []gpuCapacityEntry `json:"capacity"`
	Warnings []string           `json:"warnings"`
}

type gpuCapacityCached struct {
	at   time.Time
	caps []gpuCapacityEntry
}

var gpuCapacityCache sync.Map // serviceID → gpuCapacityCached

// projectGPUCapacity handles GET /project/{id}/gpu-capacity.
func (h *Handler) projectGPUCapacity(w http.ResponseWriter, r *http.Request) {
	_, proj, ok := h.resolveForMember(w, r)
	if !ok {
		return
	}
	resp := gpuCapacityResponse{Visible: proj.GpuCapacityVisible, Capacity: []gpuCapacityEntry{}, Warnings: []string{}}
	if !proj.GpuCapacityVisible {
		httpx.OK(w, resp)
		return
	}
	// An explicit service the project is not attached to is refused (#215), not answered with
	// another provider's capacity.
	serviceID, err := h.resolveServiceID(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	if serviceID == "" || h.esSvc == nil {
		resp.Warnings = append(resp.Warnings, "GPU capacity is unavailable for this project.")
		httpx.OK(w, resp)
		return
	}
	es, err := h.esSvc.Get(r.Context(), serviceID)
	if err != nil || es == nil || !es.IsProxmox() {
		resp.Warnings = append(resp.Warnings, "GPU capacity is unavailable because the cloud service is not ready.")
		httpx.OK(w, resp)
		return
	}
	resp.Region = h.pveRegion(proj, es)
	caps, err := h.gpuCapacityForService(r.Context(), es)
	if err != nil && caps == nil {
		resp.Warnings = append(resp.Warnings, "GPU capacity is currently unavailable.")
		httpx.OK(w, resp)
		return
	}
	if err != nil {
		slog.Warn("gpu capacity: read the clusters", "serviceId", es.ID, "err", err)
		resp.Warnings = append(resp.Warnings, "GPU capacity for Kubernetes nodes is currently unavailable.")
	}
	resp.Capacity = caps
	httpx.OK(w, resp)
}

// gpuCapacityForService counts the cards of each GPU model and the free ones among them across the cluster, those for
// servers and those for Kubernetes nodes apart, cached briefly. With an error beside it the answer has the cards of servers
// and none for nodes: the clusters could not be read.
func (h *Handler) gpuCapacityForService(ctx context.Context, es *externalservice.ExternalService) ([]gpuCapacityEntry, error) {
	key := es.ID
	if v, ok := gpuCapacityCache.Load(key); ok {
		if entry := v.(gpuCapacityCached); time.Since(entry.at) < gpuCapacityTTL {
			return entry.caps, nil
		}
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return nil, err
	}
	aliases := es.PVEGPUAliases()
	cards, err := h.gpuCards(ctx, ps, es, "")
	if err != nil {
		return nil, err
	}
	var pools pve.GPUPools
	var unread error
	if es.PVEHasKubernetesGPUs() { // it reads the mappings once more, which no other site has to pay for
		pools, err = h.kubernetesGPUs(ctx, ps, es, func(ctx context.Context) (pending pve.GPUPending, _ error) {
			pending, unread = h.KubernetesGPUHolds(ctx, es)
			return pending, nil
		})
	}
	if err != nil {
		return nil, err
	}
	caps := make([]gpuCapacityEntry, 0, len(aliases))
	for _, alias := range slices.Sorted(maps.Keys(aliases)) {
		e := gpuCapacityEntry{Model: alias}
		e.Total, e.Available = cards.Count(alias)
		e.MaxPerServer, e.MaxOnOneSocket = cards.Room(alias)
		if slices.ContainsFunc(aliases[alias], func(id string) bool { return es.PVEKubernetesGPUAliasOf(id) != "" }) {
			e.Kubernetes = &kubernetesGPUCapacity{}
			e.Kubernetes.Total, e.Kubernetes.Available, e.Kubernetes.MaxPerServer = pools.Count(alias)
			if unread != nil { // the clusters: what they are to get is not known, and no node group can be made either
				e.Kubernetes.Available, e.Kubernetes.MaxPerServer = 0, 0
			}
		}
		caps = append(caps, e)
	}
	if unread != nil {
		return caps, unread // not kept
	}
	gpuCapacityCache.Store(key, gpuCapacityCached{at: time.Now(), caps: caps})
	return caps, nil
}
