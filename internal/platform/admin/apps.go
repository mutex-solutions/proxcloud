package admin

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) SetApps(p *project.Handler) { h.apps = p }

func (h *Handler) routeApps(r chi.Router) {
	r.Get("/apps", h.appCatalogue)
	r.Put("/apps/{name}", h.setAppOffer)
}

func (h *Handler) appGate(w http.ResponseWriter, r *http.Request, permission string) bool {
	if !h.require(w, r, permission) {
		return false
	}
	if h.apps == nil {
		httpx.Err(w, 503, 503, "Apps are not configured")
		return false
	}
	return true
}

func (h *Handler) appCatalogue(w http.ResponseWriter, r *http.Request) {
	if !h.appGate(w, r, "admin:service:read") {
		return
	}
	rows, err := h.apps.AppCatalogue(r.Context())
	if !httpx.WriteError(w, err) {
		httpx.OK(w, rows)
	}
}

func (h *Handler) setAppOffer(w http.ResponseWriter, r *http.Request) {
	if !h.appGate(w, r, "admin:service:manage") {
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeStrictBody(w, r, &body) {
		return
	}
	if body.Enabled == nil {
		httpx.WriteError(w, httpx.BadRequest("enabled is required"))
		return
	}
	ctx := r.Context()
	name := chi.URLParam(r, "name")
	if httpx.WriteError(w, h.apps.SetAppOffer(ctx, name, *body.Enabled, operatorEvent(httpx.RC(ctx)).Actor.ID)) {
		return
	}
	audit.RecordResource(ctx, "APP_OFFER", name)
	httpx.OK(w, body)
}
