package adminapi

import (
	"context"
	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"net/http"
)

type workerIntentWriter func(context.Context, string, metal.WorkerIntentRequest, string) (metal.WorkerIntent, bool, error)

func (h *Handler) SetMetalWorkerIntent(f workerIntentWriter) { h.metalIntent = f }

func (h *Handler) recordWorkerIntent(w http.ResponseWriter, r *http.Request) {
	var in metal.WorkerIntentRequest
	if !metalBody(w, r, &in) {
		return
	}
	id := chi.URLParam(r, "id")
	out, created, err := h.metalIntent(r.Context(), id, in, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	if created {
		h.logAdmin(r, "CREATE", "METAL_WORKER_INTENT", in.RequestID, "")
		writeCreated(w, out)
	} else {
		writeEntity(w, out)
	}
}

func (h *Handler) readWorkerIntent(w http.ResponseWriter, r *http.Request) {
	out, err := h.metal.WorkerIntent(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "request"))
	if !metalError(w, err) {
		writeEntity(w, out)
	}
}

func (h *Handler) cancelWorkerIntent(w http.ResponseWriter, r *http.Request) {
	var in metal.CancelWorkerIntent
	if !metalBody(w, r, &in) {
		return
	}
	if in.RequestID != chi.URLParam(r, "request") {
		metalError(w, metal.ErrInvalid)
		return
	}
	out, changed, err := h.metal.CancelWorkerIntent(r.Context(), chi.URLParam(r, "id"), in, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	if changed {
		h.logAdmin(r, "UPDATE", "METAL_WORKER_INTENT", in.RequestID, "")
	}
	writeEntity(w, out)
}

type workerBinder func(ctx context.Context, leaseID, requestID, actor string) (metal.WorkerIntent, error)

func (h *Handler) SetMetalWorkerBind(bind workerBinder) { h.metalWorkerBind = bind }

func (h *Handler) bindWorkerIntent(w http.ResponseWriter, r *http.Request) {
	id, request := chi.URLParam(r, "id"), chi.URLParam(r, "request")
	out, err := h.metalWorkerBind(r.Context(), id, request, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	writeEntity(w, out)
}
