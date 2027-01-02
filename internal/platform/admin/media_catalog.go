package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) SetMediaCatalog(repo *media.Repo, mediaOps *project.Handler) {
	h.mediaCatalog, h.mediaRecovery = repo, mediaOps
}

func (h *Handler) routeMediaCatalog(r chi.Router) {
	r.Get("/service/{id}/media-attempts", h.listMediaAttempts)
	r.Post("/service/{id}/media-attempts/{mediaId}/resolve", h.resolveMediaAttempt)
	r.Get("/service/{id}/media-catalog", h.listMediaCatalog)
	r.Get("/service/{id}/media-catalog/releases", h.listMediaCatalogReleases)
	r.Post("/service/{id}/media-catalog", h.importMediaCatalog)
	r.Delete("/service/{id}/media-catalog/{mediaId}", h.removeMediaCatalog)
	r.Put("/service/{id}/media-catalog/{mediaId}/licence", h.acknowledgeMediaCatalogLicence)
}

type catalogMediaView struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	State           string    `json:"state"`
	Size            int64     `json:"sizeBytes"`
	SHA256          string    `json:"sha256,omitempty"`
	ReleaseID       string    `json:"releaseId,omitempty"`
	Licence         string    `json:"licenceRevision,omitempty"`
	Approved        bool      `json:"provenanceApproved"`
	AcknowledgedBy  string    `json:"acknowledgedBy,omitempty"`
	AcknowledgedAt  time.Time `json:"acknowledgedAt,omitzero"`
	InUse           bool      `json:"inUse"`
	RemovalEligible bool      `json:"removalEligible"`
	Visible         bool      `json:"customerVisible"`
}

func viewCatalogMedia(row media.Row, offerOpen bool) catalogMediaView {
	v := catalogMediaView{ID: row.ID, Name: row.Name, State: row.State, Size: row.Size, SHA256: row.SHA256,
		Approved: row.CatalogVerified(), InUse: row.HasClaims(), Visible: offerOpen && row.CustomerReady(), RemovalEligible: row.CatalogRemovalEligible(),
		ReleaseID: row.CatalogReleaseID}
	if release, ok := media.ApprovedCatalogRelease(v.ReleaseID); ok {
		v.Licence = release.LicenceRevision
	}
	if row.CatalogProvenance != nil {
		v.ReleaseID, v.Licence = row.CatalogProvenance.ReleaseID, row.CatalogProvenance.LicenceRevision
	}
	if row.CatalogLicenceApplies() {
		v.AcknowledgedBy, v.AcknowledgedAt = row.CatalogLicence.By, row.CatalogLicence.At
	}
	return v
}

func (h *Handler) mediaCatalogProvider(w http.ResponseWriter, r *http.Request, permission string) *externalservice.ExternalService {
	rc := httpx.FromRequest(r)
	if rc == nil || rc.ProjectToken != nil {
		httpx.WriteError(w, httpx.Forbidden("An operator account is required"))
		return nil
	}
	if !h.require(w, r, permission) {
		return nil
	}
	if h.mediaCatalog == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Site media catalog unavailable")
		return nil
	}
	es, ok := h.loadServiceOr(w, r, chi.URLParam(r, "id"))
	if !ok {
		return nil
	}
	if !es.IsProxmox() {
		httpx.WriteError(w, httpx.NotFound("No site media catalog for this provider"))
		return nil
	}
	return es
}

func (h *Handler) listMediaCatalog(w http.ResponseWriter, r *http.Request) {
	es := h.mediaCatalogProvider(w, r, "admin:service:read")
	if es == nil {
		return
	}
	rows, err := h.mediaCatalog.ListCatalog(r.Context(), es.ID)
	if writeCatalogError(w, err) {
		return
	}
	open := !es.IsDisabled() && es.Offered(externalservice.OfferServerMedia)
	views := make([]catalogMediaView, 0, len(rows))
	for _, row := range rows {
		if row.ServiceID == es.ID && row.ProjectID == "" {
			views = append(views, viewCatalogMedia(row, open))
		}
	}
	sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, views)
}

func (h *Handler) listMediaCatalogReleases(w http.ResponseWriter, r *http.Request) {
	if h.mediaCatalogProvider(w, r, "admin:service:read") == nil {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, media.ApprovedCatalogReleases())
}

func readCatalogRelease(w http.ResponseWriter, r *http.Request) (string, error) {
	var request struct {
		ReleaseID string `json:"releaseId"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&request); err != nil || dec.Decode(new(any)) != io.EOF || request.ReleaseID == "" {
		return "", httpx.BadRequest("Provide an approved catalog releaseId")
	}
	return request.ReleaseID, nil
}

func (h *Handler) importMediaCatalog(w http.ResponseWriter, r *http.Request) {
	es := h.mediaRecoveryProvider(w, r)
	if es == nil {
		return
	}
	id, err := readCatalogRelease(w, r)
	if writeCatalogError(w, err) {
		return
	}
	if h.mediaRecovery == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Site media catalog import unavailable")
		return
	}
	row, reused, err := h.mediaRecovery.ImportCatalogMedia(r.Context(), es, id, httpx.FromRequest(r).Sub)
	if writeCatalogError(w, err) {
		return
	}
	status := http.StatusOK
	if !reused {
		switch row.State {
		case media.Ready:
			status = http.StatusCreated
		case media.Failed:
			status = http.StatusUnprocessableEntity
		default:
			status = http.StatusAccepted
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	view := viewCatalogMedia(row, !es.IsDisabled() && es.Offered(externalservice.OfferServerMedia))
	httpx.Raw(w, status, httpx.Response[catalogMediaView]{Data: &view})
}

func (h *Handler) removeMediaCatalog(w http.ResponseWriter, r *http.Request) {
	es := h.mediaRecoveryProvider(w, r)
	if es == nil {
		return
	}
	if h.mediaRecovery == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Site media catalog unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 90*time.Second)
	defer cancel()
	if writeCatalogError(w, h.mediaRecovery.RemoveCatalogMedia(ctx, es, chi.URLParam(r, "mediaId"))) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func readCatalogLicence(w http.ResponseWriter, r *http.Request) error {
	var request struct {
		AcceptedLicence bool `json:"acceptedLicence"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&request); err != nil || dec.Decode(new(any)) != io.EOF || !request.AcceptedLicence {
		return httpx.BadRequest("Acknowledge that you have read the licence for this catalog ISO")
	}
	return nil
}

func (h *Handler) acknowledgeMediaCatalogLicence(w http.ResponseWriter, r *http.Request) {
	es := h.mediaCatalogProvider(w, r, "admin:service:manage")
	if es == nil {
		return
	}
	rc := httpx.FromRequest(r)
	if rc.Sub == "" || rc.PAT || rc.SigV4KeyID != "" {
		httpx.WriteError(w, httpx.Forbidden("A signed-in operator must acknowledge the licence"))
		return
	}
	if httpx.WriteError(w, readCatalogLicence(w, r)) {
		return
	}
	row, err := h.mediaCatalog.AcknowledgeCatalogLicence(r.Context(), es.ID, chi.URLParam(r, "mediaId"), rc.Sub)
	if writeCatalogError(w, err) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, viewCatalogMedia(row, !es.IsDisabled() && es.Offered(externalservice.OfferServerMedia)))
}

func writeCatalogError(w http.ResponseWriter, err error) bool {
	const conflict = http.StatusConflict
	switch {
	case errors.Is(err, media.ErrNotFound):
		err = httpx.NotFound("Catalog ISO not found")
	case errors.Is(err, media.ErrCatalogUnverified):
		err = httpx.NewError(conflict, conflict, "No approved release matches this catalog ISO")
	case errors.Is(err, media.ErrInUse):
		err = httpx.NewError(conflict, conflict, "The catalog ISO is in use or has an unconfirmed attachment")
	case errors.Is(err, media.ErrState):
		msg := "The catalog ISO has an active or unverified storage operation"
		if held := (*pve.MediaHeldError)(nil); errors.As(err, &held) {
			msg = "The catalog ISO cannot be removed yet: " + held.Error()
		}
		err = httpx.NewError(conflict, conflict, msg)
	}
	return httpx.WriteError(w, err)
}
