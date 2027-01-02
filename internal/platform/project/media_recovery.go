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
				if row, err = h.settleStagedFor(ctx, row); err != nil || len(row.StagedFor) != 0 || row.Source == media.MetalSource {
					return err
				}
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
		if held := (*pve.MediaHeldError)(nil); errors.As(err, &held) {
			log.Warn("an ISO is not removed yet because of a guest, trying again", "mediaId", candidate.ID, "serviceId", candidate.ServiceID, "vmid", held.VMID, "node", held.Node, "reason", held.Reason)
		} else if err != nil && !errors.Is(err, media.ErrState) && !errors.Is(err, media.ErrNotFound) {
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
	state := "deleted"
	err := h.withMediaLock(ctx, id, func(ctx context.Context) error {
		row, err := h.mediaRepo.Get(ctx, es.ID, in.ProjectID, id)
		if err != nil {
			return err
		}
		if in.Outcome == "gone" {
			return h.writeOffMediaLocked(ctx, es, row, &in)
		}
		row, err = h.reconcileMediaLocked(ctx, es, row, &in)
		state = row.State
		return err
	})
	return state, err
}

// writeOffMediaLocked drops the journal of a copy or removal whose original storage is lost. It never deletes a file.
func (h *Handler) writeOffMediaLocked(ctx context.Context, es *externalservice.ExternalService, row media.Row, in *MediaResolution) error {
	if (row.State != media.Deleting && row.State != media.Checking) || len(row.Attempts) != 1 || in.Actor == "" || h.audit == nil ||
		in.Attempt != row.Attempts[0].Name || in.ClusterKey != row.ClusterKey || in.Backing != row.Attempts[0].Backing {
		return media.ErrState
	}
	ctx, ps, unlock, err := h.lockMediaRecovery(ctx, es)
	if err != nil {
		return err
	}
	defer unlock()
	a := row.Attempts[0]
	if row.State == media.Checking {
		// Unlike a removal, a checking copy still fences uploads to this site. Do not release it for a transient
		// outage, an unreadable inventory, or a writer that might still occupy the provider spool.
		if a.Settled || a.Name != "pc-"+row.ID+"-1.iso" || a.Node == "" || a.Storage == "" || a.Backing == "" ||
			!ps.C.CanWriteOffMediaCopy(ctx, row.ClusterKey, a) {
			return media.ErrState
		}
	} else if file, err := mediaOnOriginalBacking(ctx, ps.C, row, a); err == nil && file != nil {
		return media.ErrState
	}
	return h.cloud.DB().WithTx(ctx, func(ctx context.Context) error {
		if row.State == media.Checking {
			err = h.mediaRepo.ForgetCheckingCopy(ctx, row)
		} else if row.ProjectID != "" {
			err = h.mediaRepo.DeleteStored(ctx, row, time.Now().UTC())
		} else if _, err = h.mediaRepo.Edit(ctx, es.ID, "", row.ID, func(r *media.Row) error { r.Volume = ""; return nil }); err == nil {
			err = h.mediaRepo.DeleteCatalog(ctx, es.ID, row.ID)
		}
		if err != nil {
			return err
		}
		return h.auditMediaResolution(ctx, row, in)
	})
}

func (h *Handler) auditMediaResolution(ctx context.Context, row media.Row, in *MediaResolution) error {
	ev := audit.AdminEvent(in.Actor, in.Actor)
	ev.Action, ev.EventContext, ev.ResourceType, ev.ResourceID, ev.Outcome = "RESOLVE_ISO_COPY", audit.ContextPlatform, "MEDIA", row.ID, audit.OutcomeSuccess
	ev.ResourceMetadata = map[string]any{"serviceId": row.ServiceID, "attempt": in.Attempt, "clusterKey": row.ClusterKey, "backing": in.Backing, "outcome": in.Outcome}
	return h.audit.Log(ctx, ev)
}
