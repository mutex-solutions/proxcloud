package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

func (h *Handler) SetPVEMedia(repo *media.Repo, dir string) { h.mediaRepo, h.mediaDir = repo, dir }

type mediaView struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	State      string    `json:"state"`
	Size       int64     `json:"sizeBytes"`
	Offset     int64     `json:"offset"`
	SHA256     string    `json:"sha256,omitempty"`
	Source     string    `json:"source"`
	Catalog    bool      `json:"catalog"`
	UsedBy     []string  `json:"usedBy,omitempty"`
	AcceptedBy string    `json:"acceptedBy,omitempty"`
	AcceptedAt time.Time `json:"acceptedAt,omitzero"`
}

func showMedia(row media.Row) mediaView {
	m := mediaView{ID: row.ID, Name: row.Name, State: row.State, Size: row.Size, Offset: row.Offset,
		SHA256: row.SHA256, Source: row.Source, Catalog: row.ProjectID == ""}
	if !m.Catalog {
		m.UsedBy, m.AcceptedBy, m.AcceptedAt = row.UsedBy, row.AcceptedBy, row.AcceptedAt
	}
	return m
}

func (h *Handler) mediaProvider(r *http.Request, proj *Project) (*externalservice.ExternalService, error) {
	if h.mediaRepo == nil {
		return nil, mediaUnavailable()
	}
	id, err := h.resolveServiceID(r, proj)
	if err != nil || id == "" {
		if err == nil {
			err = mediaUnavailable()
		}
		return nil, err
	}
	es, err := h.esSvc.Get(r.Context(), id)
	if err != nil || !es.IsProxmox() {
		return nil, mediaUnavailable()
	}
	return es, nil
}

func mediaUnavailable() error {
	return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Customer ISO media is not available on this provider")
}

func mediaConflict(msg string) *httpx.HTTPError {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, msg)
}

type mediaLimits struct {
	ServiceID        string              `json:"serviceId"`
	ImportEnabled    bool                `json:"importEnabled"`
	InstallEnabled   bool                `json:"installEnabled"`
	InstallHardware  []pve.MediaHardware `json:"installHardware"`
	UploadEnabled    bool                `json:"uploadEnabled"`
	CanManage        bool                `json:"canManage"`
	MaxGiB           int                 `json:"maxGiB"`
	MaxPerProject    int                 `json:"maxPerProject"`
	URLMaxHours      int                 `json:"urlMaxHours"`
	ProjectCount     int64               `json:"projectCount"`
	UploadChunkBytes int                 `json:"uploadChunkBytes"`
}

// This projects only the configured offer. Live node qualification, capacity,
// permissions and the locked reservation are still checked on each import.
func (h *Handler) mediaLimits(es *externalservice.ExternalService, count int64) mediaLimits {
	m := es.PVEMediaSettings()
	_, storeErr := es.PVEMediaStore()
	enabled := filepath.IsAbs(h.mediaDir) && storeErr == nil && !es.IsDisabled() && es.Offered(externalservice.OfferServerMedia) &&
		m.StagingGiB > 0 && m.StagingGiB <= 1<<20 && m.MaxGiB <= 1<<20
	return mediaLimits{ServiceID: es.ID, ImportEnabled: enabled && m.URL && m.URLMaxHours <= 24*7,
		UploadEnabled: enabled && m.Upload && h.mediaUploadEnabled, UploadChunkBytes: media.UploadChunkSize, MaxGiB: m.MaxGiB,
		MaxPerProject: m.MaxPerProject, URLMaxHours: m.URLMaxHours, ProjectCount: count}
}

func (h *Handler) mediaCapabilities(w http.ResponseWriter, r *http.Request) {
	u, proj, ok := h.resolveForMember(w, r)
	if !ok {
		return
	}
	es, err := h.mediaProvider(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	manage, err := h.policy.HasProjectPermission(r.Context(), u.Sub, proj, rbac.ProjectCloudResourceManage)
	if err != nil {
		h.fail(w, err)
		return
	}
	count, err := h.mediaRepo.ProjectCount(r.Context(), proj.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	limits := h.mediaLimits(es, count)
	limits.CanManage = manage
	limits.InstallHardware = []pve.MediaHardware{}
	// A provider read that times out must not hide the library or block cleanup.
	if manage && refuseNewUsage(proj) == nil {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		limits.InstallHardware = append(limits.InstallHardware, h.mediaInstallHardware(ctx, es)...)
		limits.InstallEnabled = len(limits.InstallHardware) > 0
	}
	limits.UploadEnabled = limits.UploadEnabled && mediaBrowserSession(r)
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, limits)
}

func (h *Handler) listMedia(w http.ResponseWriter, r *http.Request) {
	_, proj, ok := h.resolveForMember(w, r)
	if !ok {
		return
	}
	es, err := h.mediaProvider(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	rows, err := h.mediaRepo.List(r.Context(), pgdoc.M{"serviceId": es.ID, "projectId": proj.ID, "source": pgdoc.M{"$ne": media.MetalSource}})
	if err != nil {
		h.fail(w, err)
		return
	}
	if es.Offered(externalservice.OfferServerMedia) && !es.IsDisabled() {
		catalog, err := h.mediaRepo.ListCatalog(r.Context(), es.ID)
		if err != nil {
			h.fail(w, err)
			return
		}
		rows = append(rows, visibleMediaCatalog(es.ID, catalog)...)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	out := make([]mediaView, 0, len(rows))
	for _, row := range rows {
		out = append(out, showMedia(row))
	}
	httpx.OK(w, out)
}

func visibleMediaCatalog(service string, rows []media.Row) []media.Row {
	var visible []media.Row
	for _, row := range rows {
		if row.ProjectID == "" && row.ServiceID == service && row.CustomerReady() {
			visible = append(visible, row)
		}
	}
	return visible
}

func (h *Handler) mediaQuota(ctx context.Context, projectID, serviceID string) (int, error) {
	rows, err := h.mediaRepo.List(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID})
	var used int
	for _, row := range rows {
		used += gibUp(row.QuotaBytes())
	}
	return used, err
}

func (h *Handler) reserveMedia(ctx context.Context, p *Project, es *externalservice.ExternalService, row *media.Row, dir string, size int64) error {
	db := h.cloud.DB()
	if p != nil {
		if h.pveReservations == nil {
			return mediaUnavailable()
		}
		if p.ID == "" || row.ProjectID != p.ID || row.Source == media.CatalogSource {
			return media.ErrState
		}
		for _, c := range []*pgdoc.Store{h.pveReservations.col, kamajiScaled(db)} {
			if err := c.Ensure(ctx); err != nil {
				return err
			}
		}
		if err := h.cloud.Ensure(ctx); err != nil {
			return err
		}
		if h.csiGW != nil && h.csiGW.Reg != nil {
			if _, err := h.csiGW.Reg.ProjectBytes(ctx, p.ID, es.ID); err != nil {
				return err
			}
		}
	} else if row.ProjectID != "" || row.Source != media.CatalogSource || row.CatalogReleaseID == "" {
		return media.ErrState
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		// All project/provider ISO reservations conservatively share one disk
		// budget, even on clusters where different pods have separate volumes.
		if err := db.LockXact(ctx, media.AdmissionLock); err != nil {
			return err
		}
		if !h.mediaProviderCurrent(ctx, es) { // also: removed since the request began
			return mediaUnavailable()
		}
		settings := es.PVEMediaSettings()
		if p != nil {
			if err := db.LockXact(ctx, pveQuotaLock(es.ID, p.ID)); err != nil {
				return err
			}
			// Serialize admission with the project status write. Teardown must either
			// see this row, or have already closed admission before its scan.
			live, err := h.svc.repo.findForUpdate(ctx, p.ID)
			if err != nil {
				return err
			}
			if live == nil || !live.HasService(es.ID) || refuseNewUsage(live) != nil {
				return mediaConflict("The project cannot create new media on this provider")
			}
			if herr := h.enforcePVEQuota(ctx, live, es, pveQuotaDemand{DiskGb: gibUp(size)}); herr != nil {
				return herr
			}
			if row.Source == media.UploadSource {
				n, err := h.mediaRepo.OpenUploadCount(ctx, p.ID)
				if err != nil {
					return err
				}
				if n != 0 {
					return mediaConflict("This project already has a staged browser ISO; resume or remove it first")
				}
			}
			count, err := h.mediaRepo.ProjectCount(ctx, p.ID)
			if err != nil {
				return err
			}
			if count >= int64(settings.MaxPerProject) {
				return mediaConflict("This project has reached its limit of customer ISO files")
			}
		} else if existing, err := h.mediaRepo.FindCatalogImport(ctx, es.ID, row.CatalogReleaseID); err == nil {
			*row = existing
			return errCatalogAdmitted
		} else if !errors.Is(err, media.ErrNotFound) {
			return err
		}
		total, err := h.stagingHeld(ctx)
		if err != nil {
			return err
		}
		free, err := media.FreeBytes(dir)
		if err != nil {
			return err
		}
		if budget := int64(settings.StagingGiB) << 30; size > budget || total > budget-size || uint64(total+size) > free {
			return mediaConflict("There is not enough staging space for this ISO")
		}
		row.StagingBytes, row.Size = size, size
		return h.mediaRepo.Insert(ctx, row)
	})
}

func (h *Handler) stagingHeld(ctx context.Context) (total int64, err error) {
	rows, err := h.mediaRepo.List(ctx, pgdoc.M{"stagingBytes": pgdoc.M{"$gt": 0}})
	for _, row := range rows {
		total += row.StagingBytes
	}
	return total, err
}

type mediaCreateRequest struct {
	Name            string               `json:"name"`
	URL             string               `json:"url"`
	Size            *int64               `json:"sizeBytes"`
	SHA256          string               `json:"sha256"`
	Compression     media.URLCompression `json:"compression"`
	PackedSHA256    string               `json:"packedSha256"`
	AcceptedLicence bool                 `json:"acceptedLicence"`
}

func readMediaCreate(w http.ResponseWriter, r *http.Request) (mediaCreateRequest, error) {
	var in mediaCreateRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.Decode(new(any)) != io.EOF {
		return in, httpx.BadRequest("Provide the ISO name, URL or exact file size, and licence confirmation")
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || utf8.RuneCountInString(in.Name) > 120 || strings.ContainsFunc(in.Name, unicode.IsControl) || !in.AcceptedLicence {
		return in, httpx.BadRequest("Provide an ISO name of 1–120 characters and licence confirmation")
	}
	if (in.URL == "") == (in.Size == nil) || in.Size != nil && *in.Size <= 0 {
		return in, httpx.BadRequest("Provide exactly one of a URL or a positive exact sizeBytes")
	}
	if in.Size != nil && (in.Compression != media.URLRaw || in.PackedSHA256 != "") {
		return in, httpx.BadRequest("Compression and packedSha256 are supported only for ISO URL imports")
	}
	if err := media.ValidateURLCompression(in.Compression, in.PackedSHA256); err != nil {
		return in, mediaSourceError(err)
	}
	return in, nil
}

func (h *Handler) createMedia(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	if err := refuseNewUsage(proj); err != nil {
		h.fail(w, err)
		return
	}
	es, err := h.mediaProvider(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	m := es.PVEMediaSettings()
	in, err := readMediaCreate(w, r)
	if err != nil {
		h.fail(w, err)
		return
	}
	if in.Size != nil {
		h.createMediaUpload(w, r, u, proj, es, in)
		return
	}
	if !h.mediaLimits(es, 0).ImportEnabled {
		h.fail(w, mediaUnavailable())
		return
	}
	ps, ok := h.pveService(w, es)
	if !ok {
		return
	}
	if _, err := h.mediaNode(r.Context(), ps.C, m.Storage); err != nil {
		h.fail(w, err) // don't contact the source when S6 gates every node
		return
	}
	if err := h.mediaCopyFree(r.Context(), es.ID); err != nil {
		h.fail(w, err)
		return
	}
	ctx, cancel := h.detachedMedia(r.Context())
	defer cancel()
	row := media.Row{ID: pgdoc.NewID(), ServiceID: es.ID, ProjectID: proj.ID, Region: es.PVERegion(), State: media.Fetching, Source: media.URLSource, Name: in.Name,
		AcceptedBy: u.Sub, AcceptedAt: time.Now().UTC()}
	stage := h.mediaURLStage(proj, es, &row)
	stage.URL, stage.SHA256, stage.Compression, stage.PackedSHA256 = in.URL, in.SHA256, in.Compression, in.PackedSHA256
	var result media.Row
	err = h.stageAndPushURL(ctx, row.ID, stage.Stage, func(ctx context.Context, staged media.Staged) error {
		var err error
		result, err = h.pushMedia(ctx, ps, es, row, staged, h.mediaNode)
		return err
	})
	if err != nil {
		h.fail(w, mediaUploadError(err))
		return
	}
	h.mediaAudit(u, proj, result, audit.ActionCreate)
	writeMediaResult(w, result)
}

// mediaAudit logs what a member did to an ISO of the project. The event never names the source URL: it can hold a
// credential.
func (h *Handler) mediaAudit(u *user.User, p *Project, row media.Row, action string) {
	ev := newProjectEvent(u, p, action)
	ev.ResourceType, ev.ResourceID, ev.ResourceDisplayName = cloud.TypeMedia, row.ID, row.Name
	ev.ResourceMetadata = map[string]any{"serviceId": row.ServiceID, "source": row.Source, "sizeBytes": row.Size, "state": row.State}
	if row.State == media.Failed && action != audit.ActionDelete {
		ev.Outcome = audit.OutcomeFailure
	}
	h.audit.LogAsync(ev)
}

// detachedMedia is for a download that outlasts a closed page or a gateway timeout, but not an API drain. The stage
// bounds its duration.
func (h *Handler) detachedMedia(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if h.mediaUploadLife == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(h.mediaUploadLife, cancel)
	return ctx, func() { stop(); cancel() }
}

// How often a finished download asks for the lock of its row, and the pause between two tries: about a minute.
const mediaLockTries, mediaLockWait = 12, 5 * time.Second

// A finished download waits this long for the provider's upload lock: one other upload may hold it for pve.ImportTimeout.
// ponytail: the waiting downloads take no turns; a queue is needed only if one of them loses to the others for this long.
const mediaUploadWait = pve.ImportTimeout + time.Minute

// errUploadBusy is pushMedia's answer before it touched the provider: the staged file is as good as before.
var errUploadBusy = mediaConflict("A provider upload is in progress or still being checked")

// mediaCopyFree refuses a download that could not be copied to the provider when it ends: an ISO copy is running there,
// or its outcome is not known and an operator has to settle it.
func (h *Handler) mediaCopyFree(ctx context.Context, serviceID string) error {
	err := h.mediaRepo.UploadHold(ctx, serviceID)
	if errors.Is(err, media.ErrUploadHold) {
		return mediaConflict("Another ISO copy on this provider is running or still being checked. Try again when it is settled; if that takes long, contact your operator")
	}
	return err
}

// The stage file stays locked from before reservation through the push. Only
// the provider step needs a database lock session, not the hours-long fetch
// or the wait for another upload on the provider.
func (h *Handler) stageAndPushURL(ctx context.Context, id string,
	fetch func(context.Context) (media.Staged, func(context.Context) error, error),
	push func(context.Context, media.Staged) error) error {
	staged, cleanup, err := fetch(ctx)
	if cleanup != nil {
		defer func() {
			if err := cleanup(ctx); err != nil {
				slog.Warn("ISO staging cleanup did not finish", "mediaId", id)
			}
		}()
	}
	if err != nil {
		return err
	}
	for deadline := time.Now().Add(mediaUploadWait); ; {
		err := h.awaitMediaLock(ctx, id, func(ctx context.Context) error { return push(ctx, staged) })
		if !errors.Is(err, errUploadBusy) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(mediaLockWait):
		}
	}
}

// The recovery pass or a full lock pool can hold the row for a moment: do not throw a finished download away for that.
func (h *Handler) awaitMediaLock(ctx context.Context, id string, fn func(context.Context) error) error {
	for try := 1; ; try++ {
		ran := false
		err := h.withMediaLock(ctx, id, func(ctx context.Context) error { ran = true; return fn(ctx) })
		if err == nil || ran || try == mediaLockTries {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(mediaLockWait):
		}
	}
}

// All URL imports reserve the same bounded staging budget. A nil project is
// reserved for the pinned catalog importer; customer paths always pass a project.
func (h *Handler) mediaURLStage(proj *Project, es *externalservice.ExternalService, row *media.Row) media.URLStage {
	m := es.PVEMediaSettings()
	return media.URLStage{Open: h.mediaOpen, Dir: h.mediaDir, Filename: "pc-iso-" + row.ID, MaxBytes: int64(m.MaxGiB) << 30,
		Timeout: time.Duration(m.URLMaxHours) * time.Hour, Stall: time.Minute, Blocked: importAlso(es.PVENetworkConfig().BlockedCIDRs),
		Reserve: func(ctx context.Context, volume, inode string, size int64) (func(context.Context) error, error) {
			row.StageVolume, row.StageInode = volume, inode
			if err := h.reserveMedia(ctx, proj, es, row, h.mediaDir, size); err != nil {
				return nil, err
			}
			reservation := *row
			return func(ctx context.Context) error { return h.releaseURLStage(ctx, reservation) }, nil
		}}
}

func writeMediaResult(w http.ResponseWriter, row media.Row) {
	if row.State == media.Checking {
		view := showMedia(row)
		httpx.Raw(w, http.StatusAccepted, httpx.Response[mediaView]{Data: &view})
		return
	}
	view := showMedia(row)
	if row.State == media.Failed {
		httpx.Raw(w, http.StatusUnprocessableEntity, httpx.Response[mediaView]{Data: &view})
		return
	}
	httpx.Raw(w, http.StatusCreated, httpx.Response[mediaView]{Data: &view})
}

func mediaSourceError(err error) error {
	var h *httpx.HTTPError
	var safe *safeurl.Refusal
	switch {
	case errors.As(err, &h):
		return h
	case errors.As(err, &safe):
		return httpx.BadRequest(safe.Msg)
	}
	for _, validation := range []error{media.ErrCompressed, media.ErrDisk, media.ErrNotISO, media.ErrSize, media.ErrStalled, media.ErrDigest, media.ErrBadDigest,
		media.ErrURLCompression, media.ErrBadPackedDigest, media.ErrPackedDigest, media.ErrPackedStream, media.ErrCatalogSignature, context.DeadlineExceeded} {
		if errors.Is(err, validation) {
			return httpx.BadRequest(validation.Error())
		}
	}
	return mediaUnavailable() // don't reflect URLs, local paths or database errors
}

// Recovery and DELETE hold the row lock. RemoveURLStage also requires the
// file lock, so neither can remove a live download.
func (h *Handler) cleanURLStage(ctx context.Context, row media.Row) error {
	if row.Source != media.URLSource && row.Source != media.CatalogSource {
		return media.ErrState
	}
	root, err := h.openStagingVolume(row)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := media.RemoveURLStage(root, row.ID, row.StageInode); err != nil {
		return err
	}
	return h.releaseURLStage(ctx, row)
}

func (h *Handler) releaseURLStage(ctx context.Context, row media.Row) error {
	_, err := h.mediaRepo.Edit(ctx, row.ServiceID, row.ProjectID, row.ID, func(r *media.Row) error {
		if r.Source != row.Source || r.StageVolume != row.StageVolume || r.StageInode != row.StageInode || row.StageInode == "" {
			return media.ErrState
		}
		r.StagingBytes = 0
		if r.State == media.Fetching && len(r.Attempts) == 0 && r.Volume == "" {
			r.State, r.Size = media.Failed, 0
		}
		return nil
	})
	return err
}

func (h *Handler) mediaProviderCurrent(ctx context.Context, es *externalservice.ExternalService) bool {
	live, err := h.esSvc.Get(ctx, es.ID)
	return err == nil && !live.IsDisabled() && live.Offered(externalservice.OfferServerMedia) && live.PVEMediaSettings() == es.PVEMediaSettings() &&
		live.ObservationGeneration != "" && live.ObservationGeneration == es.ObservationGeneration
}

func (h *Handler) mediaNode(ctx context.Context, c *pve.Client, store string) (string, error) {
	nodes, err := c.MediaNodes(ctx, store)
	if err == nil {
		for _, n := range nodes {
			if n.Node != "" && n.Problem == "" {
				return n.Node, nil
			}
		}
	}
	return "", mediaConflict("No Proxmox node is qualified for this customer ISO store")
}

func (h *Handler) pushMedia(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, row media.Row, staged media.Staged,
	qualifiedNode func(context.Context, *pve.Client, string) (string, error),
) (media.Row, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pve.ImportTimeout)
	defer cancel()
	if h.mediaUploadLife != nil {
		// Keep the copy alive when the browser disconnects, not when the API
		// drains. A journaled POST remains checking.
		stop := context.AfterFunc(h.mediaUploadLife, cancel)
		defer stop()
		if h.mediaUploadLife.Err() != nil {
			return row, mediaUnavailable()
		}
	}
	ctx, unlock, err := ps.LockImportUpload(ctx)
	if err != nil {
		return row, errUploadBusy
	}
	defer unlock()
	if !h.mediaProviderCurrent(ctx, es) {
		return row, mediaUnavailable()
	}
	if row.ProjectID != "" {
		project, err := h.svc.GetProjectByID(ctx, row.ProjectID)
		if err != nil || !project.HasService(es.ID) || refuseNewUsage(project) != nil {
			return row, mediaConflict("The project cannot create new media on this provider")
		}
	} else {
		row.Size, row.SHA256 = staged.Size, staged.SHA256
		if row.CatalogProvenance == nil || row.CatalogReleaseID != row.CatalogProvenance.ReleaseID || !row.CatalogVerified() {
			return row, media.ErrCatalogUnverified
		}
	}
	store := es.PVEMediaSettings().Storage
	node, err := qualifiedNode(ctx, ps.C, store)
	if err != nil {
		return row, err
	}
	if problem := ps.C.MediaStoreProblem(ctx, store); problem != "" {
		return row, mediaConflict("The configured customer ISO store is no longer suitable")
	}
	if err := ps.C.MediaUploadRoom(ctx, node, store, staged.Size, es.PVEStorageHeadroomPct()); err != nil {
		return row, mediaConflict("The ISO store or API node has insufficient room for the upload")
	}
	backing, err := ps.C.MediaBacking(ctx, node, store)
	if err != nil {
		return row, mediaUnavailable()
	}
	cluster := ps.C.MediaClusterKey(ctx, node)
	if cluster == "" {
		return row, mediaConflict("The Proxmox cluster identity could not be verified")
	}
	taskNodes, err := ps.C.MediaTaskNodes(ctx, node)
	if err != nil {
		return row, mediaUnavailable()
	}
	name := "pc-" + row.ID + "-1.iso"
	if file, err := ps.C.MediaFile(ctx, node, store, name); err != nil || file != nil {
		return row, mediaConflict("The intended ISO storage name could not be verified as unused")
	}
	row, err = h.mediaRepo.Edit(ctx, es.ID, row.ProjectID, row.ID, func(r *media.Row) error {
		if r.CatalogReleaseID != row.CatalogReleaseID || r.State != media.Fetching || len(r.Attempts) != 0 {
			return media.ErrState
		}
		r.State, r.Size, r.Offset, r.SHA256 = media.Checking, staged.Size, staged.Size, staged.SHA256
		r.ClusterKey, r.CatalogProvenance = cluster, row.CatalogProvenance
		r.Attempts = []media.Attempt{{Name: name, Node: node, Storage: store, Backing: backing, TaskNodes: taskNodes, Size: staged.Size, StartedAt: time.Now().UTC()}}
		return nil
	})
	if err != nil {
		return row, err
	}
	a := row.Attempts[0]
	up, err := ps.C.UploadMedia(ctx, a.Node, a.Storage, a.Name, staged.File, a.Size)
	if err != nil {
		// No reply is not proof the copy never began. No second POST or
		// delete is safe; checking keeps its disk quota and provider fence.
		slog.Warn("ISO copy outcome unknown", "mediaId", row.ID)
		return row, nil
	}
	row, err = h.mediaRepo.Edit(ctx, es.ID, row.ProjectID, row.ID, func(r *media.Row) error {
		r.Attempts[0].UPID = string(up)
		return nil
	})
	if err != nil {
		return row, err
	}
	_ = ps.C.WaitTask(ctx, up)
	result, err := h.settleMedia(ctx, ps.C, row, nil)
	if err != nil {
		return row, nil // the recovery pass will read the task again
	}
	return result, nil
}

func mediaOnOriginalBacking(ctx context.Context, c *pve.Client, row media.Row, a media.Attempt) (*pve.StorageContent, error) {
	if row.ClusterKey == "" || row.ClusterKey != c.MediaClusterKey(ctx, a.Node) {
		return nil, media.ErrState
	}
	if same, err := c.SameMediaBacking(ctx, a.Node, a.Storage, a.Backing); err != nil || !same {
		return nil, media.ErrState
	}
	return c.MediaFile(ctx, a.Node, a.Storage, a.Name)
}

func stoppedMediaCopy(ctx context.Context, c *pve.Client, a media.Attempt, inspected bool) (bool, error) {
	if a.UPID == "" {
		if inspected && c.MediaCopiesIdle(ctx, a.Node, a.TaskNodes) {
			return true, nil
		}
		return false, media.ErrState
	}
	up := pve.UPID(a.UPID)
	if a.TaskNodes != "" && !slices.Contains(strings.Split(a.TaskNodes, ","), up.Node()) {
		return false, media.ErrState
	}
	ok, err := c.MediaCopyStopped(ctx, up)
	if err != nil {
		return false, media.ErrState
	}
	return ok, nil
}

func (h *Handler) settleMedia(ctx context.Context, c *pve.Client, row media.Row, resolution *MediaResolution) (media.Row, error) {
	if row.State != media.Checking || len(row.Attempts) != 1 || row.Volume != "" || row.HasClaims() {
		return row, media.ErrState
	}
	a := row.Attempts[0]
	if a.Settled || a.Name != "pc-"+row.ID+"-1.iso" || a.Node == "" || a.Storage == "" || a.Backing == "" ||
		a.StartedAt.IsZero() || a.Size <= 0 || row.Size != a.Size || len(row.SHA256) != 64 ||
		row.ClusterKey == "" || row.ClusterKey != c.MediaClusterKey(ctx, a.Node) {
		return row, media.ErrState
	}
	if resolution != nil && (resolution.Actor == "" || h.audit == nil || resolution.Attempt != a.Name ||
		resolution.ClusterKey != row.ClusterKey || resolution.Backing != a.Backing) {
		return row, media.ErrState
	}
	copyOK, err := stoppedMediaCopy(ctx, c, a, resolution != nil)
	if err != nil {
		return row, err
	}
	if same, err := c.SameMediaBacking(ctx, a.Node, a.Storage, a.Backing); err != nil || !same {
		return row, media.ErrState
	}
	file, err := c.MediaFile(ctx, a.Node, a.Storage, a.Name)
	if err != nil || file != nil && (!copyOK || file.Size != a.Size || a.UPID == "" && int64(file.CTime) < a.StartedAt.Unix() ||
		file.SHA256 != "" && !strings.EqualFold(file.SHA256, row.SHA256)) {
		return row, media.ErrState
	}
	if resolution != nil && !(file == nil && resolution.Outcome == "absent" || file != nil && resolution.Outcome == "present") {
		return row, media.ErrState
	}
	apply := func(r *media.Row) error {
		if r.State != media.Checking || len(r.Attempts) != 1 || r.Attempts[0] != a || r.ClusterKey != row.ClusterKey ||
			r.Size != row.Size || r.SHA256 != row.SHA256 || r.Volume != "" || r.HasClaims() {
			return media.ErrState
		}
		r.Attempts[0].Settled = true
		if file == nil {
			r.State, r.Size = media.Failed, 0
		} else {
			r.Attempts[0].CTime = int64(file.CTime)
			r.State, r.Volume, r.Node, r.ReadyAt, r.Size = media.Ready, file.VolID, a.Node, time.Now().UTC(), file.Size
		}
		return nil
	}
	if resolution == nil {
		return h.mediaRepo.Edit(ctx, row.ServiceID, row.ProjectID, row.ID, apply)
	}
	// Commit the manager's decision and the state transition together.
	var result media.Row
	err = h.cloud.DB().WithTx(ctx, func(ctx context.Context) error {
		var err error
		result, err = h.mediaRepo.Edit(ctx, row.ServiceID, row.ProjectID, row.ID, apply)
		if err != nil {
			return err
		}
		return h.auditMediaResolution(ctx, result, resolution)
	})
	return result, err
}

func (h *Handler) deleteMedia(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	es, err := h.mediaProvider(r, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	id := chi.URLParam(r, "mediaId")
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	row, err := h.mediaRepo.Get(ctx, es.ID, p.ID, id) // for the audit event: the delete takes the name with it
	if err == nil {
		err = h.removeMedia(ctx, es, p.ID, id)
	}
	if err != nil {
		switch {
		case errors.Is(err, media.ErrNotFound):
			err = httpx.NotFound("ISO media not found")
		case errors.Is(err, media.ErrInUse):
			err = mediaConflict("The ISO is attached to a server, or reserved by an attach that was not confirmed. Stop that server and eject the ISO first")
		case errors.Is(err, media.ErrState), errors.Is(err, media.ErrStageVolume):
			err = mediaConflict("The ISO still has an active or unverified storage operation")
		}
		h.fail(w, err)
		return
	}
	h.mediaAudit(u, p, row, audit.ActionDelete)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) removeMedia(ctx context.Context, es *externalservice.ExternalService, projectID, id string) error {
	if projectID == "" {
		return media.ErrState
	}
	return h.withMediaLock(ctx, id, func(ctx context.Context) error {
		return h.removeMediaLocked(ctx, es, projectID, id)
	})
}

func (h *Handler) removeMediaLocked(ctx context.Context, es *externalservice.ExternalService, projectID, id string) error {
	row, err := h.mediaRepo.Get(ctx, es.ID, projectID, id)
	if err == nil {
		row, err = h.settleStagedFor(ctx, row)
	}
	if err != nil {
		return err
	}
	if row.HasClaims() || len(row.StagedFor) != 0 {
		return media.ErrInUse
	}
	if row.Source == media.MetalSource {
		return nil // gone with its last use
	}
	if projectID == "" {
		return h.removeCatalogMediaLocked(ctx, es, row)
	}
	if row.Source == media.UploadSource && len(row.Attempts) == 0 {
		return h.removeUnpushedUploadLocked(ctx, row)
	}
	if row.StagingBytes != 0 {
		if row.Source == media.UploadSource {
			err = h.cleanUploadStage(ctx, row, nil)
		} else {
			err = h.cleanURLStage(ctx, row)
		}
		if err != nil {
			return err
		}
	}
	ctx, ps, unlock, err := h.lockMediaRecovery(ctx, es)
	if err != nil {
		return err
	}
	defer unlock()
	if row.State == media.Checking {
		if _, err = h.settleMedia(ctx, ps.C, row, nil); err != nil {
			return err
		}
	}
	row, err = h.mediaRepo.Edit(ctx, es.ID, projectID, id, (*media.Row).BeginDelete)
	if err != nil {
		return err
	}
	if err := removeMediaCopy(ctx, ps, row); err != nil {
		return err
	}
	if row.Volume != "" {
		return h.mediaRepo.DeleteStored(ctx, row, time.Now().UTC())
	}
	return h.mediaRepo.Delete(ctx, es.ID, projectID, id)
}

// removeMediaCopy runs under the operation and provider locks after the row
// enters Deleting. A retry after a successful DELETE observes the file absent.
// The row keeps its volume: a project row bills until DeleteStored ends it.
func removeMediaCopy(ctx context.Context, ps *pve.Service, row media.Row) error {
	c := ps.C
	if row.Volume == "" {
		return nil
	}
	if len(row.Attempts) != 1 {
		return media.ErrState
	}
	a := row.Attempts[0]
	if a.Name != "pc-"+row.ID+"-1.iso" || row.Volume != a.Storage+":iso/"+a.Name {
		return media.ErrState
	}
	file, err := mediaOnOriginalBacking(ctx, c, row, a)
	if err != nil || file != nil && (file.Size != a.Size || int64(file.CTime) != a.CTime || file.SHA256 != "" && !strings.EqualFold(file.SHA256, row.SHA256)) {
		return media.ErrState
	}
	if file != nil {
		if err := ps.MediaUnreferenced(ctx, row.ProjectID, a.Name); err != nil {
			return fmt.Errorf("%w: %w", media.ErrState, err) // for the log and the operator: callers answer a customer by ErrState
		}
		if err := c.DeleteStorageVolume(ctx, a.Node, a.Storage, "iso/"+a.Name); err != nil {
			return media.ErrState
		}
		if file, err = mediaOnOriginalBacking(ctx, c, row, a); err != nil || file != nil {
			return media.ErrState
		}
	}
	return nil
}

func (h *Handler) removeProjectMedia(ctx context.Context, es *externalservice.ExternalService, projectID string) error {
	if projectID == "" {
		return media.ErrState
	}
	if h.mediaRepo == nil {
		return nil
	}
	rows, err := h.mediaRepo.List(ctx, pgdoc.M{"serviceId": es.ID, "projectId": projectID})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := h.removeMedia(ctx, es, projectID, row.ID); err != nil && !errors.Is(err, media.ErrNotFound) {
			return fmt.Errorf("remove ISO %s (the provider's Storage page lists one that is stuck under Unconfirmed ISO copies): %w", row.ID, err)
		}
	}
	return nil
}
