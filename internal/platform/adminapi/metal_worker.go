package adminapi

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

func (h *Handler) SetMetalWorkerCheck(f func(context.Context, string, metal.WorkerCheck) (metal.WorkerReport, error)) {
	h.metalWorker = f
}

func (h *Handler) metalWorkerCheck(w http.ResponseWriter, r *http.Request) {
	var in metal.WorkerCheck
	if !metalBody(w, r, &in) {
		return
	}
	out, err := h.metalWorker(r.Context(), chi.URLParam(r, "id"), in)
	if !metalError(w, err) {
		writeEntity(w, out)
	}
}
