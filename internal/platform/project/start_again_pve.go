package project

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// keepStartAgain is pve.Service.StartAgain for the server of row cr.
func (h *Handler) keepStartAgain(cr *cloud.CloudResource) func(context.Context, *cloud.StartAgain) error {
	return func(ctx context.Context, rec *cloud.StartAgain) error {
		if err := h.cloud.SetStartAgain(ctx, cr, rec); err != nil {
			return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The action could not be recorded, so the server was not stopped. Try again").WithCause(err)
		}
		return nil
	}
}

// finishRollback sets the network back that an interrupted rollback left as the snapshot has it, before an action that
// starts the server and ends the record of it. The caller has the server's admission.
func (h *Handler) finishRollback(ctx context.Context, es *externalservice.ExternalService, cr *cloud.CloudResource) error {
	rec, err := h.cloud.StartAgainOf(ctx, cr)
	if err != nil || rec == nil || len(rec.SnapshotCards) == 0 {
		return err
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "proxmox client not ready")
	}
	if err := ps.FinishRollback(ctx, cr.ProjectID, cr.ExternalID, *rec); err != nil {
		return pveVolumeErr(err)
	}
	return nil
}

// StartStoppedServers starts the servers of a project that a restore, a rollback or a resize stopped and that the API did
// not start again, because it ended in between. The sync calls it after it settled the restores. A server with an action or
// a rebuild under way, or whose restore is not settled, waits for the next run.
func (h *Handler) StartStoppedServers(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, projectID string) error {
	if h.serverRebuilds == nil || h.sdnLock == nil {
		return nil // nothing would tell an action that is still running
	}
	rows, err := h.cloud.ServersToStartAgain(ctx, es.ID, projectID)
	if err != nil {
		return err
	}
	var result error
	for i := range rows {
		if err := h.startStoppedServer(ctx, ps, es, &rows[i]); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (h *Handler) startStoppedServer(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, row *cloud.CloudResource) error {
	work, release, err := h.admitRebuildWait(ctx, 0, row.ProjectID, es.ID, row.ExternalID)
	var busy *httpx.HTTPError
	if errors.As(err, &busy) && busy.Status == http.StatusConflict {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	// Read again under the admission: the action, or the customer, can have ended the record, and the project its use.
	rec, err := h.cloud.StartAgainOf(work, row)
	if err != nil || rec == nil {
		return err
	}
	if pending, err := h.cloud.PendingVolumeRestore(work, row); err != nil || pending != nil {
		return err
	}
	proj, err := h.svc.GetProjectByID(work, row.ProjectID)
	if err != nil || !proj.IsEnabled() {
		return err
	}
	scoped := *ps
	scoped.RestoreEgress = RestoreServerEgress(h.cloud.DB(), ps)
	up, done, err := scoped.StartStopped(pve.WithGatewayRow(work, row), row.ProjectID, row.ExternalID, *rec)
	if !done {
		return err
	}
	if err != nil {
		slog.Warn("a server that an interrupted action stopped stays off", "project", row.ProjectID, "server", row.ExternalID, "err", err)
	}
	if up == "" {
		return h.cloud.SetStartAgain(work, row, nil)
	}
	slog.Info("started a server that an interrupted action left off", "project", row.ProjectID, "server", row.ExternalID)
	// SetPowerTask ends the record too. It stays when nothing would follow the start and show on the row that it failed: the
	// next sync then looks at the server again.
	return h.cloud.DB().WithTx(work, func(tc context.Context) error {
		if err := h.cloud.SetPowerTask(tc, row.ID, up.Digest(), false); err != nil {
			return err
		}
		if !h.serverPowerQueue(tc, es, proj, row.ID, row.ExternalID, string(up), "START") && h.powerJobs != nil {
			return errors.New("the start of the server could not be queued to be followed")
		}
		return nil
	})
}
