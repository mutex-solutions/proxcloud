package project

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type imageBuild struct {
	ID                          string `json:"_id"`
	RowID, JobID, ReservationID string
	ProjectID, ServiceID        string
	By, ByName, Credential      string
	ServiceAccount              bool
	State                       pve.ImageCreateState
}

// The quota lock, reservation, pending resource, journal, job and optional
// Idempotency-Key all commit together. A lost response can only replay that row.
func (h *Handler) queueImage(ctx context.Context, u *user.User, proj *Project, es *externalservice.ExternalService, st pve.ImageCreateState) (*cloud.CloudResource, error) {
	unavailable := httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The image create could not be recorded. Try again")
	if h.imageBuilds == nil || h.pveReservations == nil || h.cloud.Ensure(ctx) != nil {
		return nil, unavailable
	}
	h.preparePVEQuota(ctx, proj, es)
	if !h.pveReservations.ready.Load() {
		return nil, unavailable
	}
	now := time.Now().UTC()
	b := imageBuild{ID: pve.NewBuildName(), ProjectID: proj.ID, ServiceID: es.ID, State: st,
		By: u.Sub, ByName: u.FirstName, Credential: u.Credential, ServiceAccount: u.ServiceAccount}
	payload, _ := json.Marshal(serverJobPayload{BuildID: b.ID})
	var saved *cloud.CloudResource
	err := h.imageBuilds.DB().WithTx(ctx, func(tc context.Context) error {
		id, _, herr := h.reservePVEServer(tc, proj, es, pveQuotaDemand{DiskGb: gibUp(st.Size)}, "", 0, "")
		if herr != nil {
			return herr
		}
		// A submitted clone can outlive the normal reservation TTL. Only
		// settlement, not age, releases this disk.
		b.ReservationID = id
		ok, err := h.pveReservations.col.SetByID(tc, id, pgdoc.M{"dispatched": true}, nil)
		if err != nil || !ok {
			return unavailable
		}
		b.JobID, err = h.serverJobs.EnqueueTx(tc, durablejobs.ImageCreate, b.ID, payload, serverJobAttempts)
		if err != nil {
			return err
		}
		saved, err = h.cloud.Insert(tc, &cloud.CloudResource{Type: cloud.TypeImage, ExternalID: b.ID,
			ServiceID: es.ID, Region: h.pveRegion(proj, es), ProjectID: proj.ID,
			Data:      map[string]any{"jobId": b.JobID, "image": map[string]any{"name": st.Name, "status": "pending", "visibility": "private"}},
			UpdatedAt: &now, Info: &cloud.Info{CreatedAt: &now, UpdatedAt: &now}})
		if err != nil {
			return err
		}
		b.RowID = saved.ID
		if _, err := h.imageBuilds.InsertOne(tc, b); err != nil {
			return err
		}
		return h.bindQueuedCreate(tc, saved, b.JobID, now)
	})
	if err != nil {
		var he *httpx.HTTPError
		if errors.As(err, &he) {
			return nil, he
		}
		return nil, unavailable
	}
	if a, _ := ctx.Value(createAttemptKey{}).(*createAttempt); a != nil {
		a.queued = true
	}
	return saved, nil
}

// Never log a provider message or task exit text: either can echo VM config.
func imageJobReason(err error) string {
	var api *pve.APIError
	var failed *pve.TaskFailedError
	switch {
	case errors.As(err, &failed):
		return "provider task failed"
	case errors.Is(err, pve.ErrBuildBusy):
		return "VM locked, busy or waiting for a change"
	case errors.As(err, &api):
		return "provider HTTP " + strconv.Itoa(api.Status) + " " + http.StatusText(api.Status)
	case errors.Is(err, pve.ErrImageCloneFailed):
		return "image clone no longer present"
	case errors.Is(err, pve.ErrBuildUnproven):
		return "cannot verify clone ownership"
	case errors.Is(err, context.DeadlineExceeded):
		return "provider operation timed out"
	}
	return "could not verify or update the image"
}

func (h *Handler) runImageJob(ctx context.Context, j *durablejobs.Job) error {
	var p serverJobPayload
	if err := durablejobs.DecodePayload(j.Payload, &p, 0); err != nil {
		return j.RejectPayload(ctx, h.serverJobs, slog.Default(), err)
	}
	if p.BuildID == "" || p.BuildID != j.Key {
		return h.serverJobs.Fail(ctx, j, 0, true, "invalid_payload")
	}
	var b imageBuild
	found, err := h.imageBuilds.Get(ctx, p.BuildID, &b)
	if err != nil {
		return err
	}
	if !found || b.JobID != j.ID {
		return h.serverJobs.Fail(ctx, j, 0, true, "image_journal_missing")
	}
	row, err := h.cloud.FindByID(ctx, b.RowID)
	if err != nil {
		return err
	}
	vmid, step := b.State.VMID, b.State.Step
	warn := func(reason string) {
		slog.Warn("pve image create", "job", j.ID, "project", b.ProjectID, "service", b.ServiceID,
			"source", b.State.SourceID, "vmid", vmid, "step", step, "err", reason)
	}
	wait := func(reason string) error {
		warn(reason)
		return h.serverJobs.Defer(ctx, j, serverJobBusyWait, "image_pending")
	}
	if row == nil || row.Type != cloud.TypeImage || row.ProjectID != b.ProjectID || row.ServiceID != b.ServiceID || row.ExternalID != b.ID || row.Data["jobId"] != j.ID {
		return wait("pending image does not match journal")
	}
	proj, err := h.svc.GetProjectByID(ctx, b.ProjectID)
	if err != nil {
		return wait("project unavailable")
	}
	es, err := h.esSvc.Get(ctx, b.ServiceID)
	if err != nil || es == nil || !es.IsProxmox() || !proj.HasService(es.ID) {
		return wait("provider unavailable for project")
	}
	if b.State.VMID == 0 && refuseNewUsage(proj) != nil {
		return h.endImageJob(ctx, j, &b, proj, row, "The project cannot create an image on this provider")
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return wait("cannot open provider connection")
	}
	work, release, err := h.admitRebuild(ctx, proj.ID, es.ID, strconv.Itoa(b.State.SourceID))
	if err != nil {
		return wait("cannot acquire source server for image creation")
	}
	defer release()
	err = ps.ResumeImage(work, proj.ID, &b.State, func(cfg pve.VMConfig) bool {
		return pveCapacityDisk(cfg, es.PVEEffectiveStorageClass) == nil
	}, func(ctx context.Context) error {
		if b.State.VMID != 0 { // keep the attempted ID for the log even on refusal
			vmid, step = b.State.VMID, b.State.Step
		}
		return h.serverJobs.Checkpoint(ctx, j, func(tc context.Context) error {
			ok, err := h.imageBuilds.Replace(tc, b.ID, &b)
			if err == nil && !ok {
				return durablejobs.ErrLeaseLost
			}
			return err
		})
	})
	if err != nil {
		// The runner logs returned errors. Do not forward a joined provider error.
		if errors.Is(err, durablejobs.ErrLeaseLost) || durablejobs.LeaseLost(ctx) {
			return durablejobs.ErrLeaseLost
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A lock refusal can clear during a backup. Time alone never releases
		// a reservation while a clone might exist.
		if errors.Is(err, pve.ErrImageCloneFailed) || b.State.VMID == 0 && errors.Is(err, pve.ErrBuildBusy) && time.Since(j.CreatedAt) >= serverJobGiveUp {
			reason := imageJobReason(err)
			if b.State.CutOff {
				reason = "image clone was cut off; its unfinished VM is still there"
			}
			warn(reason)
			return h.endImageJob(ctx, j, &b, proj, row, "The provider could not clone the server")
		}
		var conflict *pve.ConflictError
		if b.State.VMID == 0 && (errors.As(err, &conflict) || errors.Is(err, pve.ErrNotInProject)) {
			return h.endImageJob(ctx, j, &b, proj, row, "The source server is no longer available for this image")
		}
		return wait(imageJobReason(err))
	}
	return h.endImageJob(ctx, j, &b, proj, row, "")
}

func (h *Handler) endImageJob(ctx context.Context, j *durablejobs.Job, b *imageBuild, proj *Project, row *cloud.CloudResource, fault string) error {
	return h.serverJobs.Complete(ctx, j, func(tc context.Context) error {
		now := time.Now().UTC()
		if fault == "" {
			id := strconv.Itoa(b.State.VMID)
			row.Data = privateImageData(b.State.Name, id, b.State.Size)
			row.Data["pveUUID"] = b.State.UUID
			if err := h.cloud.ChangeExternalID(tc, row, id); err != nil {
				return err
			}
			if err := h.cloud.StampCreatedAtIfNull(tc, row.ServiceID, id, now); err != nil {
				return err
			}
		} else {
			row.Data = map[string]any{"image": map[string]any{"name": b.State.Name, "status": "error", "visibility": "private", "fault": map[string]any{"message": fault}}}
		}
		ok, err := h.cloud.SetPendingData(tc, row, row.Data, now)
		if err != nil {
			return err
		}
		if !ok {
			return cloud.ErrRowGone
		}
		ok, err = h.pveReservations.col.DeleteOne(tc, pgdoc.M{"_id": b.ReservationID, "serviceId": b.ServiceID, "projectId": b.ProjectID, "dispatched": true})
		if err != nil {
			return err
		}
		if !ok {
			return cloud.ErrRowGone
		}
		if h.audit != nil {
			u := &user.User{Sub: b.By, FirstName: b.ByName, Credential: b.Credential, ServiceAccount: b.ServiceAccount}
			ev := newCloudResourceEvent(u, proj, "CLOUD_RESOURCE_CREATE", "", row)
			ev.ResourceMetadata["jobId"] = j.ID
			if fault != "" {
				ev.Outcome, ev.ErrorMessage = audit.OutcomeFailure, fault
			}
			if err := h.audit.Log(tc, ev); err != nil {
				return err
			}
		}
		if b.State.CutOff {
			if err := h.keepCutClone(tc, b.ServiceID, b.ProjectID, b.State.VMID, b.State.Node, b.State.BuildName); err != nil {
				return err
			}
		}
		_, err = h.imageBuilds.DeleteByID(tc, b.ID)
		return err
	})
}
