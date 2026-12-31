package project

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// RunMediaRecovery also runs with a closed offer or no local staging mount.
// A cursor lets one unavailable provider delay, but not starve, the others.
func (h *Handler) RunMediaRecovery(ctx context.Context, log *slog.Logger) {
	if h.mediaRepo == nil {
		return
	}
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	var after string
	for {
		after = h.recoverMedia(ctx, log, after)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *Handler) recoverMedia(ctx context.Context, log *slog.Logger, after string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	root, volume, err := media.UploadVolume(h.mediaDir)
	if err == nil {
		root.Close()
	}
	const limit = 64
	rows, err := h.mediaRepo.RecoveryPage(ctx, after, volume, time.Now(), limit)
	if err != nil {
		log.Warn("could not scan ISO operations", "err", err)
		return after
	}
	for _, candidate := range rows {
		if ctx.Err() != nil {
			return after
		}
		after = candidate.ID
		attempt, stop := context.WithTimeout(ctx, 30*time.Second)
		err := h.withMediaLock(attempt, candidate.ID, func(ctx context.Context) error {
			row, err := h.mediaRepo.Get(ctx, candidate.ServiceID, candidate.ProjectID, candidate.ID)
			if err != nil {
				return err
			}
			if volume != "" && row.StageVolume == volume && row.StagingBytes > 0 {
				switch row.Source {
				case media.URLSource, media.CatalogSource:
					err = h.cleanURLStage(ctx, row)
				case media.UploadSource:
					if row.UploadUntil > 0 && row.UploadUntil <= time.Now().Unix() {
						if len(row.Attempts) == 0 {
							return h.removeUnpushedUploadLocked(ctx, row)
						}
						err = h.cleanUploadStage(ctx, row, nil)
					}
				}
				if err != nil && row.State != media.Checking {
					return err
				}
			}
			if row.State != media.Deleting && (row.State != media.Checking || len(row.Attempts) != 1 || row.Attempts[0].UPID == "") {
				return nil
			}
			es, err := h.esSvc.Get(ctx, row.ServiceID)
			if err != nil || !es.IsProxmox() {
				return mediaUnavailable()
			}
			if row.State == media.Deleting {
				return h.removeMediaLocked(ctx, es, row.ProjectID, row.ID)
			}
			// A completed copy is not a request to delete the ISO.
			_, err = h.reconcileMediaLocked(ctx, es, row, nil)
			return err
		})
		stop()
		if err != nil && !errors.Is(err, media.ErrState) && !errors.Is(err, media.ErrNotFound) {
			log.Warn("could not recover ISO operation", "mediaId", candidate.ID)
		}
	}
	if len(rows) < limit {
		return ""
	}
	return after
}

func (h *Handler) lockMediaRecovery(ctx context.Context, es *externalservice.ExternalService) (context.Context, *pve.Service, func(), error) {
	if h.pveFor == nil {
		return nil, nil, nil, mediaUnavailable()
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil || ps.C == nil || ps.ServiceID != es.ID {
		return nil, nil, nil, mediaUnavailable()
	}
	work, unlock, err := ps.LockMediaRecovery(ctx)
	if err != nil {
		return nil, nil, nil, media.ErrState
	}
	return work, ps, unlock, nil
}

func (h *Handler) reconcileMediaLocked(ctx context.Context, es *externalservice.ExternalService, row media.Row, in *MediaResolution) (media.Row, error) {
	ctx, ps, unlock, err := h.lockMediaRecovery(ctx, es)
	if err != nil {
		return row, err
	}
	defer unlock()
	return h.settleMedia(ctx, ps.C, row, in)
}

type MediaResolution struct {
	ProjectID  string `json:"projectId"`
	Attempt    string `json:"attempt"`
	ClusterKey string `json:"clusterKey"`
	Backing    string `json:"backing"`
	Outcome    string `json:"outcome"`
	Actor      string `json:"-"`
}

// ResolveMedia is operator-only. Neither the operator nor recovery supplies a
// provider path or task ID. Those always come from the locked journal.
func (h *Handler) ResolveMedia(ctx context.Context, es *externalservice.ExternalService, id string, in MediaResolution) (string, error) {
	var state string
	err := h.withMediaLock(ctx, id, func(ctx context.Context) error {
		row, err := h.mediaRepo.Get(ctx, es.ID, in.ProjectID, id)
		if err != nil {
			return err
		}
		row, err = h.reconcileMediaLocked(ctx, es, row, &in)
		state = row.State
		return err
	})
	return state, err
}

func (h *Handler) auditMediaResolution(ctx context.Context, row media.Row, in *MediaResolution) error {
	ev := audit.AdminEvent(in.Actor, in.Actor)
	ev.Action, ev.EventContext, ev.ResourceType, ev.ResourceID, ev.Outcome = "RESOLVE_ISO_COPY", audit.ContextPlatform, "MEDIA", row.ID, audit.OutcomeSuccess
	ev.ResourceMetadata = map[string]any{"serviceId": row.ServiceID, "attempt": in.Attempt, "clusterKey": row.ClusterKey, "backing": in.Backing, "outcome": in.Outcome}
	return h.audit.Log(ctx, ev)
}
