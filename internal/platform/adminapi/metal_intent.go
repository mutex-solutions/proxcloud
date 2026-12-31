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

type workerBinder func(ctx context.Context, leaseID, requestID, actor string) (out metal.WorkerIntent, bound bool, err error)

func (h *Handler) SetMetalWorkerBind(bind workerBinder) { h.metalWorkerBind = bind }

func (h *Handler) bindWorkerIntent(w http.ResponseWriter, r *http.Request) {
	id, request := chi.URLParam(r, "id"), chi.URLParam(r, "request")
	out, bound, err := h.metalWorkerBind(r.Context(), id, request, h.actorEvent(r).Actor.ID)
	if bound { // the first call makes the binding and still answers 409 while the cluster applies it
		h.logAdmin(r, "UPDATE", "METAL_WORKER_INTENT", request, "")
	}
	if metalError(w, err) {
		return
	}
	writeEntity(w, out)
}

type workerJoiner func(ctx context.Context, leaseID, requestID, actor string) (metal.WorkerJoin, error)

func (h *Handler) SetMetalWorkerJoin(join workerJoiner) { h.metalWorkerJoin = join }

// joinWorkerIntent answers with a script that holds a credential: it is given out once and stored nowhere.
func (h *Handler) joinWorkerIntent(w http.ResponseWriter, r *http.Request) {
	id, request := chi.URLParam(r, "id"), chi.URLParam(r, "request")
	out, err := h.metalWorkerJoin(r.Context(), id, request, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	h.logAdmin(r, "CREATE", "METAL_WORKER_JOIN", request, "")
	w.Header().Set("Cache-Control", "no-store")
	writeCreated(w, out)
}

type workerDetacher func(ctx context.Context, leaseID, requestID string, in metal.DetachRequest, actor string) (metal.WorkerIntent, bool, error)

func (h *Handler) SetMetalWorkerDetach(detach workerDetacher) { h.metalDetach = detach }

// detachWorkerIntent answers 202 with the record of the detach, also to a repeat. The work follows.
func (h *Handler) detachWorkerIntent(w http.ResponseWriter, r *http.Request) {
	var in metal.DetachRequest
	if !metalBody(w, r, &in) {
		return
	}
	request := chi.URLParam(r, "request")
	out, changed, err := h.metalDetach(r.Context(), chi.URLParam(r, "id"), request, in, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	if changed {
		h.logAdmin(r, "UPDATE", "METAL_WORKER_INTENT", request, "")
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"data": out})
}
