package admin

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) SetMigrations(p *project.Handler) { h.migrations = p }

func (h *Handler) routeMigrations(r chi.Router) {
	r.Get("/migrations", h.migrationRead)
	r.Get("/migrations/{id}", h.migrationRead)
	r.Post("/migrations", h.migrationWrite(false))
	r.Post("/migrations/go-live", h.migrationGoLive)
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

func (h *Handler) migrationGoLive(w http.ResponseWriter, r *http.Request) {
	if !h.migrationGate(w, r, "admin:service:manage", projectUpdatePerm) {
		return
	}
	var req struct {
		Migrations []project.GoLiveRequest `json:"migrations"`
	}
	if !decodeStrictBody(w, r, &req) {
		return
	}
	if len(req.Migrations) == 0 || len(req.Migrations) > 32 {
		httpx.Err(w, 400, 400, "Choose 1 to 32 migrations")
		return
	}
	type result struct {
		ID        string             `json:"id"`
		Status    int                `json:"status"`
		Migration *project.Migration `json:"migration,omitempty"`
		Error     string             `json:"error,omitempty"`
	}
	out := make([]result, len(req.Migrations))
	for i, item := range req.Migrations {
		m, err := h.migrations.GoLiveMigration(r.Context(), item)
		if err == nil {
			out[i] = result{ID: item.ID, Status: http.StatusAccepted, Migration: m}
			continue
		}
		if len(out) == 1 {
			httpx.WriteError(w, err)
			return
		}
		var he *httpx.HTTPError
		if !errors.As(err, &he) {
			he = httpx.NewError(500, 500, "internal.error")
		}
		out[i] = result{ID: item.ID, Status: he.Status, Error: he.Msg}
	}
	// The answer is a list, so the audit event takes the migrations from here.
	done := make([]any, len(out))
	for i, o := range out {
		done[i] = map[string]any{"id": o.ID, "status": o.Status}
	}
	audit.RecordSnapshots(r.Context(), map[string]any{}, map[string]any{"migrations": done})
	httpx.Raw(w, http.StatusAccepted, httpx.Response[[]result]{Data: &out})
}
