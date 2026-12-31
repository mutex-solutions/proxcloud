package project

import (
	"context"
	"errors"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

var errCatalogAdmitted = errors.New("the provider has already admitted this release")

// ImportCatalogMedia is the operator adapter; project handlers cannot select
// this owner scope. The caller must authorize provider management first.
func (h *Handler) ImportCatalogMedia(ctx context.Context, es *externalservice.ExternalService, releaseID, actor string) (media.Row, bool, error) {
	return h.importCatalogMedia(ctx, es, releaseID, actor, media.StageCatalog, h.mediaNode)
}

func (h *Handler) importCatalogMedia(ctx context.Context, es *externalservice.ExternalService, releaseID, actor string,
	stageCatalog func(context.Context, string, media.URLStage) (media.Staged, *media.CatalogProvenance, func(context.Context) error, error),
	qualifiedNode func(context.Context, *pve.Client, string) (string, error),
) (row media.Row, reused bool, err error) {
	release, ok := media.ApprovedCatalogRelease(releaseID)
	if !ok {
		return row, false, media.ErrNotFound
	}
	if h.mediaRepo == nil || es == nil || !es.IsProxmox() || es.ID == "" || actor == "" {
		return row, false, mediaUnavailable()
	}
	if existing, err := h.mediaRepo.FindCatalogImport(ctx, es.ID, releaseID); !errors.Is(err, media.ErrNotFound) {
		return existing, err == nil, err
	}
	if h.pveFor == nil || !h.mediaLimits(es, 0).ImportEnabled || es.ObservationGeneration == "" {
		return row, false, mediaUnavailable()
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil || ps.C == nil {
		return row, false, mediaUnavailable()
	}
	if _, err := qualifiedNode(ctx, ps.C, es.PVEMediaSettings().Storage); err != nil {
		return row, false, err
	}
	// The download outlasts a closed page or a gateway timeout, but not an API drain. The stage bounds its duration.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	if h.mediaUploadLife != nil {
		defer context.AfterFunc(h.mediaUploadLife, cancel)()
	}
	row = media.Row{ID: pgdoc.NewID(), ServiceID: es.ID, Name: release.Name, State: media.Fetching, Source: media.CatalogSource,
		CatalogReleaseID: releaseID, AcceptedBy: actor, AcceptedAt: time.Now().UTC()}
	stage := h.mediaURLStage(nil, es, &row)
	err = h.stageAndPushURL(ctx, row.ID, func(ctx context.Context) (media.Staged, func(context.Context) error, error) {
		staged, provenance, cleanup, err := stageCatalog(ctx, releaseID, stage)
		if err == nil {
			row.CatalogProvenance = provenance
		}
		return staged, cleanup, err
	}, func(ctx context.Context, staged media.Staged) error {
		_, err := h.pushMedia(ctx, ps, es, row, staged, qualifiedNode)
		return err
	})
	if errors.Is(err, errCatalogAdmitted) {
		return row, true, nil
	}
	if err != nil {
		return row, false, mediaUploadError(err)
	}
	// Return the journal after the staging cleanup ran.
	row, err = h.mediaRepo.Get(ctx, es.ID, "", row.ID)
	return row, false, err
}

// RemoveCatalogMedia is operator-only; the caller authorizes provider management.
func (h *Handler) RemoveCatalogMedia(ctx context.Context, es *externalservice.ExternalService, id string) error {
	return h.withMediaLock(ctx, id, func(ctx context.Context) error {
		return h.removeMediaLocked(ctx, es, "", id)
	})
}

func (h *Handler) removeCatalogMediaLocked(ctx context.Context, es *externalservice.ExternalService, row media.Row) error {
	if !row.CatalogRemovalEligible() {
		return media.ErrState
	}
	// Either no copy was attempted, or removal already recorded its absence.
	if len(row.Attempts) == 0 || row.State == media.Deleting && row.Volume == "" {
		return h.mediaRepo.DeleteCatalog(ctx, es.ID, row.ID)
	}
	ctx, ps, unlock, err := h.lockMediaRecovery(ctx, es)
	if err != nil {
		return err
	}
	defer unlock()
	if row.State == media.Failed {
		file, err := mediaOnOriginalBacking(ctx, ps.C, row, row.Attempts[0])
		if err != nil || file != nil {
			return media.ErrState
		}
	} else {
		row, err = h.mediaRepo.Edit(ctx, es.ID, "", row.ID, (*media.Row).BeginCatalogDelete)
		if err != nil {
			return err
		}
		if err := removeMediaCopy(ctx, ps.C, row); err != nil {
			return err
		}
		if _, err := h.mediaRepo.Edit(ctx, es.ID, "", row.ID, func(r *media.Row) error { r.Volume = ""; return nil }); err != nil {
			return err
		}
	}
	return h.mediaRepo.DeleteCatalog(ctx, es.ID, row.ID)
}
