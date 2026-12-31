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
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type mediaCatalogStore interface {
	ListCatalog(context.Context, string) ([]media.Row, error)
	AcknowledgeCatalogLicence(context.Context, string, string, string) (media.Row, error)
}

type catalogMediaRemove func(context.Context, *externalservice.ExternalService, string) error

func (h *Handler) SetMediaCatalog(repo *media.Repo, remove catalogMediaRemove) {
	h.mediaCatalog, h.removeCatalogMedia = repo, remove
}

func (h *Handler) routeMediaCatalog(r chi.Router) {
	r.Get("/service/{id}/media-catalog", h.listMediaCatalog)
	r.Put("/service/{id}/media-catalog/{mediaId}/licence", h.acknowledgeMediaCatalogLicence)
	r.Delete("/service/{id}/media-catalog/{mediaId}", h.deleteMediaCatalog)
}

type catalogMediaView struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	State          string    `json:"state"`
	Size           int64     `json:"sizeBytes"`
	SHA256         string    `json:"sha256,omitempty"`
	ReleaseID      string    `json:"releaseId,omitempty"`
	Licence        string    `json:"licenceRevision,omitempty"`
	Approved       bool      `json:"provenanceApproved"`
	AcknowledgedBy string    `json:"acknowledgedBy,omitempty"`
	AcknowledgedAt time.Time `json:"acknowledgedAt,omitzero"`
	InUse          bool      `json:"inUse"`
	Visible        bool      `json:"customerVisible"`
}

func viewCatalogMedia(row media.Row, offerOpen bool) catalogMediaView {
	v := catalogMediaView{ID: row.ID, Name: row.Name, State: row.State, Size: row.Size, SHA256: row.SHA256,
		Approved: row.CatalogVerified(), InUse: row.HasClaims(), Visible: offerOpen && row.CustomerReady()}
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

func (h *Handler) deleteMediaCatalog(w http.ResponseWriter, r *http.Request) {
	es := h.mediaCatalogProvider(w, r, "admin:service:manage")
	if es == nil {
		return
	}
	if h.removeCatalogMedia == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Site media catalog cleanup unavailable")
		return
	}
	if writeCatalogError(w, h.removeCatalogMedia(r.Context(), es, chi.URLParam(r, "mediaId"))) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeCatalogError(w http.ResponseWriter, err error) bool {
	const conflict = http.StatusConflict
	switch {
	case errors.Is(err, media.ErrNotFound):
		err = httpx.NotFound("Catalog ISO not found")
	case errors.Is(err, media.ErrCatalogUnverified):
		err = httpx.NewError(conflict, conflict, "No approved release matches this catalog ISO")
	case errors.Is(err, media.ErrInUse):
		err = httpx.NewError(conflict, conflict, "The catalog ISO is in use or has an unresolved attachment")
	case errors.Is(err, media.ErrState):
		err = httpx.NewError(conflict, conflict, "The catalog ISO has an active or unverified storage operation")
	}
	return httpx.WriteError(w, err)
}
