package project

// publicnetworks.go — GET /project/{id}/public-networks: the admin-designated
// inbound bridges/vnets of the project's Proxmox provider (config.network.
// publicNetworks), filtered through the project's publicNetworkIds allow-list
// (nil = all allowed, empty = none; admin-managed via PUT /admin/project/{id}/
// public-networks). There are no floating IPs on this fork — a "public network"
// is what a server attaches its second NIC to (ATTACH_PUBLIC_NETWORK).
//
// A person signed in reads it with project visibility alone, which an access grant gives too. A project token has no
// bare visibility (rbac.Decide): it reads it with project:cloud_resource:read, which every token level holds.

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// publicNetworks handles GET /api/v1/project/{id}/public-networks.
func (h *Handler) publicNetworks(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	var proj *Project
	var err error
	if httpx.Token(r.Context()) != nil {
		if proj, ok = h.project(w, r, u, rbac.ProjectCloudResourceRead); !ok {
			return
		}
	} else if proj, err = h.svc.GetProjectToView(r.Context(), u.Sub, chi.URLParam(r, "id")); err != nil {
		h.fail(w, err)
		return
	}
	out := []map[string]any{}
	// An explicit service the project is not attached to is refused (#215), not answered with the
	// default provider's networks.
	svcID, err := h.resolveServiceID(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	if es, eerr := h.esSvc.Get(r.Context(), svcID); eerr == nil && es != nil && es.IsProxmox() {
		for _, pn := range es.PVENetworkConfig().PublicNetworks {
			if publicNetworkAllowed(proj, es.ID, pn.ID) {
				out = append(out, map[string]any{"id": pn.ID, "name": pn.Name})
			}
		}
	}
	httpx.List(w, r, out)
}

// publicNetworkAllowed accepts a bare network ID on every provider, or serviceId/networkId
// on that provider only. A nil list allows all networks; an empty list allows none.
func publicNetworkAllowed(proj *Project, serviceID, netID string) bool {
	if proj.PublicNetworkIds == nil {
		return true
	}
	for _, id := range proj.PublicNetworkIds {
		provider, network, scoped := strings.Cut(id, "/")
		if (!scoped && id == netID) || (scoped && provider == serviceID && network == netID) {
			return true
		}
	}
	return false
}
