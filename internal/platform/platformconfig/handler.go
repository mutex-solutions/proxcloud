package platformconfig

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Handler serves the client-facing platform-configuration endpoint.
type Handler struct {
	repo         *Repo
	authStrategy string // REMOTE_OIDC / LOCAL_IDP, derived from config
	adminURL     string // for the no-config onboarding redirect
	metrics      bool   // the operator lets customers scrape project metrics
}

func NewHandler(repo *Repo, authStrategy, adminURL string) *Handler {
	return &Handler{repo: repo, authStrategy: authStrategy, adminURL: adminURL}
}

// SetProjectMetrics tells the public answer that customers can scrape project metrics.
func (h *Handler) SetProjectMetrics(enabled bool) { h.metrics = enabled }

func (h *Handler) Routes(r chi.Router) {
	r.Get("/platform-configuration/default", h.getDefault)
}

// getDefault returns the default configuration or redirects to admin onboarding.
// The public project metrics flag is independent of stored configuration.
func (h *Handler) getDefault(w http.ResponseWriter, r *http.Request) {
	cfg, err := h.repo.FindDefault(r.Context())
	if err != nil {
		httpx.Err(w, http.StatusInternalServerError, 500, "internal.error")
		return
	}
	if cfg == nil {
		redirect := h.adminURL + "/onboarding"
		if !h.metrics {
			httpx.Redirect(w, redirect)
			return
		}
		httpx.Raw(w, http.StatusOK, httpx.Response[map[string]bool]{
			RedirectURL: &redirect, Data: &map[string]bool{"projectMetrics": true},
		})
		return
	}
	// This is a public path; an authenticated caller carries a non-empty Sub.
	authenticated := httpx.RC(r.Context()).Sub != ""
	dto := toDto(cfg, authenticated, h.authStrategy)
	dto.ProjectMetrics = h.metrics
	httpx.OK(w, dto)
}
