package adminapi

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

func (h *Handler) SetMetalProfiles(s *metal.Store) { h.metalProfiles = s }

func (h *Handler) routeMetalProfiles(r chi.Router) {
	r.Post("/machines/{id}/gpu-inventory", h.metalGPUInventory)
	r.Get("/machines/{id}/gpu-inventory", func(w http.ResponseWriter, r *http.Request) {
		v, err := h.metalProfiles.GPUInventoryReceipt(r.Context(), chi.URLParam(r, "id"))
		if !metalError(w, err) {
			writeEntity(w, v)
		}
	})
	r.Post("/gpu-profiles", h.metalGPUProfile)
	r.Get("/gpu-profiles/{name}/{version}", func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 32)
		if err != nil || version <= 0 {
			badRequest(w, "expected a positive profile version")
			return
		}
		v, err := h.metalProfiles.GPUProfile(r.Context(), chi.URLParam(r, "name"), int(version))
		if !metalError(w, err) {
			writeEntity(w, v)
		}
	})
	r.Post("/machines/{id}/gpu-comparisons", h.metalCompareGPU)
	r.Get("/machines/{id}/gpu-comparisons/{ref}", func(w http.ResponseWriter, r *http.Request) {
		v, err := h.metalProfiles.GPUComparison(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "ref"))
		if !metalError(w, err) {
			writeEntity(w, v)
		}
	})
}

func (h *Handler) profileReceipt(w http.ResponseWriter, r *http.Request, v any, created bool, err error, kind, id string) {
	if metalError(w, err) {
		return
	}
	if created {
		h.logAdmin(r, "CREATE", kind, id, "")
		writeCreated(w, v)
	} else {
		writeEntity(w, v)
	}
}

func (h *Handler) metalGPUInventory(w http.ResponseWriter, r *http.Request) {
	var in metal.GPUInventory
	if !metalBody(w, r, &in) {
		return
	}
	id := chi.URLParam(r, "id")
	v, created, err := h.metalProfiles.RecordGPUInventory(r.Context(), id, in, h.actorEvent(r).Actor.ID)
	h.profileReceipt(w, r, v, created, err, "METAL_GPU_INVENTORY", id)
}
func (h *Handler) metalGPUProfile(w http.ResponseWriter, r *http.Request) {
	var in metal.GPUProfile
	if !metalBody(w, r, &in) {
		return
	}
	v, created, err := h.metalProfiles.RecordGPUProfile(r.Context(), in, h.actorEvent(r).Actor.ID)
	h.profileReceipt(w, r, v, created, err, "METAL_GPU_PROFILE", in.Name)
}
func (h *Handler) metalCompareGPU(w http.ResponseWriter, r *http.Request) {
	var in metal.ProfileCheck
	if !metalBody(w, r, &in) {
		return
	}
	id := chi.URLParam(r, "id")
	v, created, err := h.metalProfiles.CompareGPUProfile(r.Context(), id, in, h.actorEvent(r).Actor.ID)
	h.profileReceipt(w, r, v, created, err, "METAL_GPU_COMPARISON", id)
}
