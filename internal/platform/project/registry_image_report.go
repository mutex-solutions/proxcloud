package project

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type registryImageReportView struct {
	Repository string                      `json:"repository"`
	Digest     string                      `json:"digest"`
	Status     string                      `json:"status"`
	ReportedAt *time.Time                  `json:"reportedAt,omitempty"`
	Counts     *registry.ImageReportCounts `json:"counts,omitempty"`
}

func (h *Handler) registryImageReport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	_, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	q := r.URL.Query()
	repository, digest := q.Get("repository"), q.Get("digest")
	repo := p.ID + "/" + repository
	if len(q["repository"]) != 1 || !registry.InProject(p.ID, repo) {
		h.fail(w, errNoRepository)
		return
	}
	if len(q["digest"]) != 1 || !registry.ValidImageReportDigest(digest) {
		h.fail(w, httpx.BadRequest("Choose an exact image digest"))
		return
	}
	reg, _, err := h.registryClient(es, registryAccess(repo, "pull"))
	if err != nil {
		h.fail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), registryPingTimeout)
	defer cancel()
	view, err := reg.readImageReport(ctx, p.ID, repository, digest, time.Now())
	if err != nil {
		// No dump of the export or arbitrary provider response errors.
		h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The registry image report is unavailable. Try again later"))
		return
	}
	httpx.OK(w, view)
}

func (o *ociRegistry) readImageReport(ctx context.Context, projectID, repository, digest string, now time.Time) (registryImageReportView, error) {
	view := registryImageReportView{Repository: repository, Digest: digest, Status: "MISSING"}
	repo := projectID + "/" + repository
	q := url.Values{"repository": {repo}, "digest": {digest}}
	resp, err := o.do(ctx, http.MethodGet, registry.ImageReportPath+"?"+q.Encode(), "application/json")
	if err != nil {
		return view, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound { // No export for the exact key, or an older front without report support.
		return view, nil
	}
	if resp.StatusCode != http.StatusOK {
		return view, errors.New("registry image report unavailable")
	}
	report, err := registry.ReadImageReport(resp.Body, repo, digest, now)
	if err != nil {
		return view, err
	}
	view.Status, view.ReportedAt, view.Counts = "CURRENT", &report.ReportedAt, report.Counts
	if now.Sub(report.ReportedAt) > registry.ImageReportMaxAge {
		view.Status = "STALE"
	}
	return view, nil
}
