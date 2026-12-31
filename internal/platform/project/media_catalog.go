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

// RemoveFailedCatalogMedia forgets an importer-owned failure so the release
// can be admitted again. It never issues a provider deletion.
func (h *Handler) RemoveFailedCatalogMedia(ctx context.Context, es *externalservice.ExternalService, id string) error {
	return h.withMediaLock(ctx, id, func(ctx context.Context) error {
		row, err := h.mediaRepo.Get(ctx, es.ID, "", id)
		if err != nil {
			return err
		}
		if row.State != media.Failed || !row.CatalogRemovalEligible() {
			return media.ErrState
		}
		if len(row.Attempts) != 0 {
			ps, unlock, err := h.lockMediaRecovery(ctx, es)
			if err != nil {
				return err
			}
			defer unlock()
			file, err := mediaOnOriginalBacking(ctx, ps.C, row, row.Attempts[0])
			if err != nil || file != nil {
				return media.ErrState
			}
		}
		return h.mediaRepo.DeleteFailedCatalog(ctx, es.ID, id)
	})
}
