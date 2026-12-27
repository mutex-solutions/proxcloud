package admin

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) SetMigrations(p *project.Handler) { h.migrations = p }

func (h *Handler) routeMigrations(r chi.Router) {
	r.Get("/migrations", h.migrationRead)
	r.Get("/migrations/{id}", h.migrationRead)
	r.Post("/migrations", h.migrationWrite(false))
	r.Post("/migrations/{id}/cancel", h.migrationWrite(false))
	r.Post("/migrations/{id}/retry", h.migrationWrite(true))
}

func (h *Handler) migrationGate(w http.ResponseWriter, r *http.Request, perms ...string) bool {
	if !h.gate(w, r, "You do not have the required permission: ", perms...) {
		return false
	}
	if h.migrations == nil {
		httpx.Err(w, 503, 503, "Migration jobs are not configured")
		return false
	}
	return true
}

func (h *Handler) migrationRead(w http.ResponseWriter, r *http.Request) {
	if !h.migrationGate(w, r, "admin:service:read") {
		return
	}
	if id := chi.URLParam(r, "id"); id != "" {
		m, err := h.migrations.Migration(r.Context(), id)
		if !httpx.WriteError(w, err) {
			httpx.OK(w, m)
		}
		return
	}
	rows, err := h.migrations.Migrations(r.Context())
	if !httpx.WriteError(w, err) {
		httpx.OK(w, rows)
	}
}

func (h *Handler) migrationWrite(retry bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.migrationGate(w, r, "admin:service:manage", projectUpdatePerm) {
			return
		}
		var m *project.Migration
		var err error
		if id := chi.URLParam(r, "id"); id != "" {
			var req struct {
				Revision int64 `json:"revision"`
			}
			if !decodeStrictBody(w, r, &req) {
				return
			}
			m, err = h.migrations.MigrationAction(r.Context(), id, req.Revision, retry)
		} else {
			var req project.MigrationRequest
			if !decodeStrictBody(w, r, &req) {
				return
			}
			m, err = h.migrations.CreateMigration(r.Context(), req)
		}
		if !httpx.WriteError(w, err) {
			httpx.Raw(w, http.StatusAccepted, httpx.Response[project.Migration]{Data: m})
		}
	}
}
