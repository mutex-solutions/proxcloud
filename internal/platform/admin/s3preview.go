package admin

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) s3UsagePreview(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, "admin:service:read") {
		return
	}
	month := r.URL.Query().Get("month")
	if _, err := s3meter.ParseMonth(month); err != nil {
		httpx.WriteError(w, httpx.BadRequest(err.Error()))
		return
	}
	l, err := s3meter.ForProvider(r.Context(), h.repo.db, chi.URLParam(r, "id"))
	if errors.Is(err, s3meter.ErrNotManaged) {
		err = httpx.NotFound("Managed S3 provider not found")
	}
	if httpx.WriteError(w, err) {
		return
	}
	p, err := l.PreviewMonth(r.Context(), month)
	if httpx.WriteError(w, err) {
		return
	}
	httpx.OK(w, p)
}
