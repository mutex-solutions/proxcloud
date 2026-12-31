package project

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const uploadOffsetHeader = "Upload-Offset"

// EnableMediaUploads is an explicit deployment opt-in: every API replica
// must see the same durable, private staging directory with working locks.
func (h *Handler) EnableMediaUploads(life context.Context, enabled bool) {
	h.mediaUploadLife = life
	if !enabled {
		return
	}
	root, _, err := media.UploadVolume(h.mediaDir)
	if err != nil {
		slog.Warn("browser ISO upload disabled: private staging volume could not be opened")
		return
	}
	root.Close()
	h.mediaUploadEnabled = true
}

func mediaBrowserSession(r *http.Request) bool {
	rc := httpx.FromRequest(r)
	return rc != nil && rc.Sub != "" && rc.Issuer != "" && !rc.PAT && rc.ProjectToken == nil && rc.SigV4KeyID == ""
}

func browserMediaRequired() error {
	return httpx.Forbidden("Use a signed-in customer session for browser ISO uploads")
}

func (h *Handler) createMediaUpload(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, in mediaCreateRequest) {
	if !mediaBrowserSession(r) {
		h.fail(w, browserMediaRequired())
		return
	}
	if !h.mediaLimits(es, 0).UploadEnabled || es.ObservationGeneration == "" {
		h.fail(w, mediaUnavailable())
		return
	}
	m := es.PVEMediaSettings()
	if *in.Size > int64(m.MaxGiB)<<30 {
		h.fail(w, mediaSourceError(media.ErrSize))
		return
	}
	if in.SHA256 != "" {
		if b, err := hex.DecodeString(in.SHA256); err != nil || len(b) != 32 {
			h.fail(w, mediaSourceError(media.ErrBadDigest))
			return
		}
	}
	ps, ok := h.pveService(w, es)
	if !ok {
		return
	}
	ctx := r.Context()
	if _, err := h.mediaNode(ctx, ps.C, m.Storage); err != nil {
		h.fail(w, err)
		return
	}
	if !h.mediaProviderCurrent(ctx, es) {
		h.fail(w, mediaUnavailable())
		return
	}
	root, volume, err := media.UploadVolume(h.mediaDir)
	if err != nil {
		h.fail(w, mediaUnavailable())
		return
	}
	defer root.Close()
	now := time.Now().UTC()
	row := media.Row{ID: pgdoc.NewID(), ServiceID: es.ID, ProjectID: proj.ID, Region: es.PVERegion(), State: media.Fetching, Source: media.UploadSource, Name: in.Name,
		AcceptedBy: u.Sub, AcceptedAt: now, StageVolume: volume, StageDigest: in.SHA256, UploadStore: m.Storage,
		UploadRevision: es.ObservationGeneration, UploadUntil: now.Add(media.UploadIdle).Unix()}
	// The file is created lazily by the first append, after the reservation
	// commits. There is no create-time gap in which cleanup can miss a file.
	if err := h.reserveMedia(ctx, proj, es, &row, h.mediaDir, *in.Size); err != nil {
		h.fail(w, err)
		return
	}
	h.mediaAudit(u, proj, row, audit.ActionCreate)
	view := showMedia(row)
	w.Header().Set("Cache-Control", "no-store")
	httpx.Raw(w, http.StatusCreated, httpx.Response[mediaView]{Data: &view})
}

// Browser uploads and provider pushes share this lock with DELETE and recovery.
// Queries use the owning DB session so a lost lock cannot advance the journal.
// URL downloads use the file lock alone until the provider push.
func (h *Handler) withMediaLock(ctx context.Context, id string, fn func(context.Context) error) error {
	ran := false
	err := h.cloud.DB().WithTryAdvisoryLock(ctx, "pve-customer-media-delete-"+id, func(ctx context.Context) error {
		ran = true
		return fn(ctx)
	})
	if err == nil && !ran {
		return media.ErrState
	}
	if errors.Is(err, context.DeadlineExceeded) && !ran && ctx.Err() == nil {
		return media.ErrState // locally bounded wait for a lock-pool slot
	}
	return err
}

func (h *Handler) uploadAccess(w http.ResponseWriter, r *http.Request, mutate bool) (*user.User, *Project, *externalservice.ExternalService, bool) {
	if !mediaBrowserSession(r) {
		h.fail(w, browserMediaRequired())
		return nil, nil, nil, false
	}
	u, ok := h.principal(w, r)
	if !ok {
		return nil, nil, nil, false
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return nil, nil, nil, false
	}
	if mutate {
		if err := refuseNewUsage(p); err != nil {
			h.fail(w, err)
			return nil, nil, nil, false
		}
	}
	es, err := h.mediaProvider(r, p)
	if err != nil {
		h.fail(w, err)
		return nil, nil, nil, false
	}
	return u, p, es, true
}

func (h *Handler) openUploadRow(r *http.Request, ctx context.Context, es *externalservice.ExternalService, p *Project, id string) (media.Row, error) {
	row, err := h.mediaRepo.Get(ctx, es.ID, p.ID, id)
	if err != nil {
		return row, err
	}
	if row.Source != media.UploadSource || row.AcceptedBy != httpx.FromRequest(r).Sub {
		return row, media.ErrNotFound
	}
	if row.State != media.Fetching || len(row.Attempts) != 0 || row.StagingBytes != row.Size || row.Size <= 0 ||
		row.UploadUntil <= time.Now().Unix() || row.Offset < 0 || row.Offset > row.Size {
		return row, media.ErrState
	}
	return row, nil
}

func (h *Handler) headMediaUpload(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.uploadAccess(w, r, false)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	row, err := h.openUploadRow(r, r.Context(), es, p, chi.URLParam(r, "mediaId"))
	if err != nil {
		h.fail(w, mediaUploadError(err))
		return
	}
	w.Header().Set(uploadOffsetHeader, strconv.FormatInt(row.Offset, 10))
	w.WriteHeader(http.StatusNoContent)
}

func mediaUploadError(err error) error {
	switch {
	case errors.Is(err, media.ErrNotFound):
		return httpx.NotFound("ISO upload not found")
	case errors.Is(err, media.ErrState):
		return mediaConflict("The ISO upload is busy, expired, or no longer staging; refresh the ISO library")
	case errors.Is(err, media.ErrStageVolume):
		return mediaConflict("The original ISO staging volume or file is not available; contact your operator")
	case errors.Is(err, media.ErrChunkRead):
		return httpx.BadRequest(media.ErrChunkRead.Error())
	default:
		return mediaSourceError(err)
	}
}

func (h *Handler) uploadStillOffered(ctx context.Context, es *externalservice.ExternalService, row media.Row) bool {
	return h.mediaLimits(es, 0).UploadEnabled && row.UploadStore == es.PVEMediaSettings().Storage &&
		row.UploadRevision != "" && row.UploadRevision == es.ObservationGeneration && h.mediaProviderCurrent(ctx, es)
}

func (h *Handler) openStagingVolume(row media.Row) (*os.Root, error) {
	root, id, err := media.UploadVolume(h.mediaDir)
	if err != nil {
		return nil, media.ErrStageVolume
	}
	if row.StageVolume == "" || row.StageVolume != id {
		root.Close()
		return nil, media.ErrStageVolume
	}
	return root, nil
}

func (h *Handler) appendMediaUpload(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.uploadAccess(w, r, true)
	if !ok {
		return
	}
	if r.ContentLength > media.UploadChunkSize {
		httpx.Err(w, http.StatusRequestEntityTooLarge, http.StatusRequestEntityTooLarge, "ISO chunks are limited to 32 MiB")
		return
	}
	offsets := r.URL.Query()["offset"]
	var offset int64
	if len(offsets) == 1 {
		n, err := strconv.ParseUint(offsets[0], 10, 63)
		if err == nil && strconv.FormatUint(n, 10) == offsets[0] {
			offset = int64(n)
		} else {
			offsets = nil
		}
	}
	if len(offsets) != 1 || r.ContentLength <= 0 || r.Body == nil {
		h.fail(w, httpx.BadRequest("Provide one non-negative offset and a positive Content-Length"))
		return
	}
	ctl := http.NewResponseController(w)
	if err := ctl.SetReadDeadline(time.Now().Add(5 * time.Minute)); err != nil {
		h.fail(w, mediaUnavailable()) // do not accept a body without a deadline
		return
	}
	defer ctl.SetReadDeadline(time.Time{})
	id := chi.URLParam(r, "mediaId")
	w.Header().Set("Cache-Control", "no-store")
	err := h.withMediaLock(r.Context(), id, func(ctx context.Context) error {
		row, err := h.openUploadRow(r, ctx, es, p, id)
		if err != nil {
			return err
		}
		if !h.uploadStillOffered(ctx, es, row) {
			return mediaUnavailable()
		}
		if row.Offset != offset {
			w.Header().Set(uploadOffsetHeader, strconv.FormatInt(row.Offset, 10))
			return mediaConflict("The ISO upload offset has changed; read Upload-Offset and try again")
		}
		if r.ContentLength > row.Size-offset {
			return media.ErrSize
		}
		root, err := h.openStagingVolume(row)
		if err != nil {
			return err
		}
		defer root.Close()
		f, err := media.OpenUpload(root, id, offset == 0)
		if errors.Is(err, os.ErrNotExist) {
			return media.ErrStageVolume
		}
		if err != nil {
			return err
		}
		defer f.Close()
		// Recheck after opening the inode. In particular, a writer that lost
		// its DB session before opening a first chunk must not write while a
		// concurrent expiry is allowed to conclude the file was absent.
		if _, err := h.openUploadRow(r, ctx, es, p, id); err != nil {
			return err
		}
		if err := media.AppendUpload(root, f, r.Body, offset, r.ContentLength, row.Size); err != nil {
			return err
		}
		// Do not truncate on an ambiguous commit. A subsequent append must
		// read the committed offset and rewind only bytes beyond that point.
		commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		row, err = h.mediaRepo.Edit(commit, es.ID, p.ID, id, func(live *media.Row) error {
			if live.State != media.Fetching || live.Offset != offset || len(live.Attempts) != 0 {
				return media.ErrState
			}
			live.Offset += r.ContentLength
			live.UploadUntil = time.Now().Add(media.UploadIdle).Unix()
			return nil
		})
		if err == nil {
			w.Header().Set(uploadOffsetHeader, strconv.FormatInt(row.Offset, 10))
		}
		return err
	})
	if err != nil {
		h.fail(w, mediaUploadError(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) completeMediaUpload(w http.ResponseWriter, r *http.Request) {
	u, p, es, ok := h.uploadAccess(w, r, true)
	if !ok {
		return
	}
	if r.ContentLength != 0 {
		h.fail(w, httpx.BadRequest("Completing an ISO upload takes no request body"))
		return
	}
	id := chi.URLParam(r, "mediaId")
	var result media.Row
	err := h.withMediaLock(r.Context(), id, func(ctx context.Context) error {
		row, err := h.openUploadRow(r, ctx, es, p, id)
		if err != nil {
			return err
		}
		if row.Offset != row.Size {
			return mediaConflict("Send all ISO bytes before completing the upload")
		}
		if !h.uploadStillOffered(ctx, es, row) || h.pveFor == nil {
			return mediaUnavailable()
		}
		ps, err := h.pveFor(es)
		if err != nil {
			return mediaUnavailable()
		}
		if _, err := h.mediaNode(ctx, ps.C, row.UploadStore); err != nil {
			return err
		}
		root, err := h.openStagingVolume(row)
		if err != nil {
			return err
		}
		defer root.Close()
		f, err := media.OpenUpload(root, id, false)
		if errors.Is(err, os.ErrNotExist) {
			return media.ErrStageVolume
		}
		if err != nil {
			return err
		}
		defer f.Close()
		limit, cancel := context.WithTimeout(ctx, 30*time.Minute)
		defer cancel()
		staged, err := media.ValidateUpload(limit, f, row.Size, int64(es.PVEMediaSettings().MaxGiB)<<30, row.StageDigest)
		if err != nil {
			return err // preserve the row for explicit cleanup or expiry
		}
		// Once the POST is journaled, this path cannot be retried even if the
		// caller loses its response. A pre-journal conflict leaves a resumable
		// session; pushMedia rereads qualification and the provider under lock.
		result, err = h.pushMedia(ctx, ps, es, row, staged, h.mediaNode)
		if err != nil {
			return err
		}
		clean, cancelClean := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelClean()
		if result.State != media.Failed && h.keepsStagedISO(clean, p, es) {
			return nil // UploadUntil ends it
		}
		if err := h.cleanUploadStage(clean, result, f); err != nil {
			slog.Warn("browser ISO staging cleanup did not finish", "mediaId", id, "err", err)
		}
		return nil
	})
	if err != nil {
		h.fail(w, mediaUploadError(err))
		return
	}
	h.mediaAudit(u, p, result, "COMPLETE_UPLOAD")
	w.Header().Set("Cache-Control", "no-store")
	writeMediaResult(w, result)
}

func (h *Handler) cleanUploadStage(ctx context.Context, row media.Row, locked *os.File) error {
	if row.StagingBytes == 0 {
		return nil
	}
	root, err := h.openStagingVolume(row)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := media.RemoveUpload(root, row.ID, locked); err != nil {
		return err
	}
	_, err = h.mediaRepo.Edit(ctx, row.ServiceID, row.ProjectID, row.ID, func(r *media.Row) error {
		if r.Source != media.UploadSource || r.StageVolume != row.StageVolume || r.State == media.Fetching {
			return media.ErrState
		}
		r.StagingBytes, r.UploadUntil, r.StageDigest = 0, 0, ""
		return nil
	})
	return err
}

func (h *Handler) removeUnpushedUploadLocked(ctx context.Context, row media.Row) error {
	row, err := h.mediaRepo.Edit(ctx, row.ServiceID, row.ProjectID, row.ID, func(r *media.Row) error {
		if r.Source != media.UploadSource || len(r.Attempts) != 0 || r.Volume != "" || len(r.UsedBy) != 0 ||
			(r.State != media.Fetching && r.State != media.Deleting) {
			return media.ErrState
		}
		r.State = media.Deleting
		return nil
	})
	if err != nil {
		return err
	}
	if err := h.cleanUploadStage(ctx, row, nil); err != nil {
		return err
	}
	return h.mediaRepo.Delete(ctx, row.ServiceID, row.ProjectID, row.ID)
}
