package admin

// pveflavors.go — admin CRUD for the Proxmox flavor catalog (pgdoc `flavor`).
// GET/POST /admin/flavors, PUT/DELETE /admin/flavors/{slug}. The client wizard
// consumes the catalog through the LIST_FLAVORS bulk action; this is the operator
// side. Gate: admin:service:manage (flavors are provider-shaping config).

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// SetPVEFlavors wires the flavor catalog repo (nil = the surface 503s).
func (h *Handler) SetPVEFlavors(r *pveflavor.Repo) { h.pveFlavors = r }

func (h *Handler) routePVEFlavors(r chi.Router) {
	r.Get("/flavors", h.pveFlavorList)
	r.Post("/flavors", h.pveFlavorUpsert)
	r.Put("/flavors/{slug}", h.pveFlavorUpsert)
	r.Delete("/flavors/{slug}", h.pveFlavorDelete)
}

func (h *Handler) pveFlavorsReady(w http.ResponseWriter) bool {
	if h.pveFlavors == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "flavor catalog not configured")
		return false
	}
	return true
}

func (h *Handler) pveFlavorList(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, "admin:service:read") || !h.pveFlavorsReady(w) {
		return
	}
	fls, err := h.pveFlavors.List(r.Context(), false)
	if httpx.WriteError(w, err) {
		return
	}
	counts := h.networkServers(r.Context(), fls)
	type row struct {
		pveflavor.Flavor
		NetworkServers *project.NetworkServers `json:"networkServers,omitempty"`
	}
	out := make([]any, len(fls))
	for i := range fls {
		o := row{Flavor: fls[i]}
		if n := counts[fls[i].Slug]; counts != nil && fls[i].NetworkMbps != nil {
			o.NetworkServers = &n
		}
		out[i] = o
	}
	httpx.List(w, r, out)
}

// networkServers counts the servers of the flavors with a network speed: nil without such a flavor, and after a failed
// count, which does not keep the catalog from opening.
func (h *Handler) networkServers(ctx context.Context, fls []pveflavor.Flavor) map[string]project.NetworkServers {
	speeds := map[string]int{}
	for _, f := range fls {
		if f.NetworkMbps != nil {
			speeds[f.Slug] = *f.NetworkMbps
		}
	}
	if len(speeds) == 0 || h.cloud == nil {
		return nil
	}
	counts, err := project.NetworkSpeedServers(ctx, h.cloud.DB(), speeds)
	if err != nil {
		slog.Warn("flavors: count the servers that follow a network speed", "err", err)
		return nil
	}
	return counts
}

func (h *Handler) pveFlavorUpsert(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, "admin:service:manage") || !h.pveFlavorsReady(w) {
		return
	}
	var body struct {
		pveflavor.Flavor
		DeletedAt json.RawMessage `json:"deletedAt"` // only DELETE can set this
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Invalid request body"))
		return
	}
	f := body.Flavor
	save := h.pveFlavors.Create
	// PUT names the slug in the path; a mismatched body slug is a client bug.
	if slug := chi.URLParam(r, "slug"); slug != "" {
		save = h.pveFlavors.Edit
		if f.Slug == "" {
			f.Slug = slug
		} else if f.Slug != slug {
			httpx.WriteError(w, httpx.BadRequest("slug in body does not match the path"))
			return
		}
	}
	if err := save(r.Context(), &f); err != nil {
		switch {
		case errors.Is(err, pveflavor.ErrDeleted):
			err = httpx.NotFound(err.Error())
		case errors.Is(err, pveflavor.ErrExists):
			err = httpx.NewError(http.StatusConflict, http.StatusConflict, err.Error())
		default:
			err = httpx.BadRequest(err.Error())
		}
		httpx.WriteError(w, err)
		return
	}
	httpx.OK(w, f)
}

func (h *Handler) pveFlavorDelete(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, "admin:service:manage") || !h.pveFlavorsReady(w) {
		return
	}
	if httpx.WriteError(w, h.pveFlavors.Delete(r.Context(), chi.URLParam(r, "slug"))) {
		return
	}
	httpx.Accepted(w)
}
