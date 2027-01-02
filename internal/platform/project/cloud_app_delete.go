package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// cloud_app_delete.go: the end of an app, by its customer, with its project, and the wait of a suspension for its step.

const (
	// appLockWait is how long a request waits for the step of a run or the read of a VPN's state that is at work.
	appLockWait = 30 * time.Second

	appDeletingSays = "The app is being deleted. If it stays here, delete it again."
	appNamesSays    = "The DNS record could not be removed yet, so the app keeps its servers and addresses. Delete the app again in a few minutes"
)

func appConflict(msg string) error {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, msg)
}

// appSave stores the row. The caller holds appLock since it read the row.
func (h *Handler) appSave(ctx context.Context, row *cloud.CloudResource, a *appRow) error {
	if err := setAppRow(row, a); err != nil {
		return err
	}
	saved, err := h.cloud.Update(ctx, row)
	if err == nil && saved == nil {
		err = cloud.ErrRowGone
	}
	return err
}

// appDeleting turns the app over to its delete: in one write it is DELETING and its run is off, so that the run's next
// claim ends the job, and the addresses made for its servers are on record, which keeps them while a DNS record may point
// at one (appHolds). The caller holds appLock.
func (h *Handler) appDeleting(ctx context.Context, row *cloud.CloudResource, a *appRow) error {
	for i := range a.Roles {
		role := &a.Roles[i]
		var err error
		if role.Addresses, err = h.appMadeFor(ctx, row.ProjectID, role.ServerRowID, role.Addresses); err != nil {
			return err
		}
	}
	return h.appInstances.DB().WithTx(ctx, func(tc context.Context) error {
		if _, err := h.appInstances.SetFieldsOne(tc, pgdoc.M{"_id": a.ID, "projectId": row.ProjectID}, pgdoc.M{"run": appRun{}}, nil); err != nil {
			return err
		}
		a.Status, a.Step, a.Message = "DELETING", "", appDeletingSays
		return h.appSave(tc, row, a)
	})
}

// appDropNames takes the app's DNS records out, those in the project's zones and its name of this cloud, and says whether
// one is left. A DNS server that does not answer is no error: the names stay on record, the sweep of the names goes on with
// them, and no address may go back before that is done.
func (h *Handler) appDropNames(ctx context.Context, projectID, appID, rowID string) (left bool, err error) {
	for _, of := range [][2]string{{projectID, "app/" + appID}, {dnsnames.Site, "app/" + rowID}} {
		held, err := h.DNSNames().Held(ctx, of[0], of[1])
		if err != nil {
			return false, err
		}
		if len(held) == 0 {
			continue
		}
		if err := h.DNSNames().Release(ctx, of[0], of[1]); err != nil {
			slog.Warn("app: remove its DNS records", "project", projectID, "app", appID, "err", err)
		}
		if held, err = h.DNSNames().Held(ctx, of[0], of[1]); err != nil {
			return false, err
		}
		left = left || len(held) > 0
	}
	return left, nil
}

// pveDeleteApp takes everything back that the app made, and nothing else, and archives the row. A role leaves the record only
// when nothing of its server is left, so each step may run again after an error or a stop. The instance goes with the row:
// without it the app cannot be read, and nobody could delete it again.
func (h *Handler) pveDeleteApp(ctx context.Context, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource) error {
	a, err := appOfRow(cr)
	if err != nil {
		return err
	}
	if h.pveFor == nil {
		return errors.New("proxmox service not configured")
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return err
	}
	ctx, release, ok, err := h.appLock(ctx, a.ID, appLockWait)
	if err != nil {
		return err
	}
	if !ok {
		return appConflict("This app is being changed, try again in a moment")
	}
	defer release()
	row, err := h.cloud.FindByID(ctx, cr.ID)
	if err != nil || row == nil { // another delete was faster
		return err
	}
	if a, err = appOfRow(row); err != nil {
		return err
	}
	for _, role := range a.Roles {
		server, err := h.cloud.FindByID(ctx, role.ServerRowID)
		if err != nil {
			return err
		}
		if server != nil && server.Type == cloud.TypeServer && server.PendingCreate() {
			if herr := pendingServerErr(server, true); herr != nil {
				return herr
			}
		}
	}
	if err := h.appDeleting(ctx, row, a); err != nil {
		return err
	}
	left, err := h.appDropNames(ctx, proj.ID, a.ID, row.ID)
	if err != nil {
		return err
	}
	if left {
		a.Message = appNamesSays + "."
		if err := h.appSave(ctx, row, a); err != nil {
			return err
		}
		return appConflict(appNamesSays)
	}
	for _, role := range a.Roles {
		if err := h.CertificateRelease(ctx, proj.ID, "app/"+a.ID+"/"+role.Name); err != nil {
			return err
		}
	}
	for len(a.Roles) > 0 {
		if err := h.appDeleteServer(ctx, ps, es, proj, row, a); err != nil {
			return err
		}
		a.Roles = a.Roles[1:]
		if err := h.appSave(ctx, row, a); err != nil {
			return err
		}
	}
	if err := h.appForget(ctx, proj.ID, a); err != nil {
		return err
	}
	// Together: the row alone would keep the networks of a VPN.
	return h.appInstances.DB().WithTx(ctx, func(tc context.Context) error {
		if _, err := h.appInstances.DeleteOne(tc, pgdoc.M{"_id": a.ID, "projectId": proj.ID}); err != nil {
			return err
		}
		return h.cloud.DeleteAndArchive(tc, row, time.Now().UTC())
	})
}

// appDeleteServer ends the server of the app's first role. Which VM that is the record says, or else, when no run has noted
// it yet, the row the create answered with, which keeps its id. Without either the role stays: nothing says that no VM is left.
func (h *Handler) appDeleteServer(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, row *cloud.CloudResource, a *appRow) error {
	role := &a.Roles[0]
	if role.UUID == "" {
		server, archived, err := h.appServerRow(ctx, proj, es.ID, role.ServerRowID)
		if err != nil {
			return err
		}
		if server == nil || server.PendingCreate() {
			gone := false
			if server != nil {
				gone, err = h.appSettleBuild(ctx, ps, proj, server)
			}
			switch {
			case errors.Is(err, pve.ErrBuildBusy):
				return appConflict("An unfinished server of this app is still locked, or its host is down. Delete the app again in a few minutes")
			case err != nil && !errors.Is(err, errBuildTooEarly):
				return err
			case !gone:
				return appConflict("It is not known yet whether an unfinished server of this app is left. Delete the app again in an hour. If that does not help, an operator has to look at this server")
			}
			// The create of the app took a public address that this server never had.
			if err := h.appRelease(ctx, es, proj, role.Addresses); err != nil || archived {
				return err
			}
			return h.cloud.DeleteAndArchive(ctx, server, time.Now().UTC())
		}
		if role.ServerID, role.UUID = server.ExternalID, strAny(server.Data["pveUUID"]); role.UUID == "" {
			if archived { // a row is archived when its VM is proved gone
				return h.appRelease(ctx, es, proj, role.Addresses)
			}
			return appConflict("The platform has not read the identity of this app's server yet. Delete the app again in a few minutes")
		}
	}
	return h.appDestroy(ctx, ps, es, proj, pve.AppGuest{ProjectID: proj.ID, ServerID: role.ServerID, UUID: role.UUID}, role.Addresses, func(held []appAddress) error {
		role.Addresses = held
		return h.appSave(ctx, row, a)
	})
}

// appsOf are the instances of a project's apps. A process without the tables has none.
func (h *Handler) appsOf(ctx context.Context, projectID string) (apps []appInstance, err error) {
	if h.appInstances != nil {
		err = h.appInstances.Find(ctx, pgdoc.M{"projectId": projectID}, &apps)
	}
	return apps, err
}

// settleApps is the apps' part of a project's deletion before anything else goes: no run works on any of them from here on,
// and their DNS records go as far as the DNS answers. What is left of those holds the addresses back (appNamesLeft).
func (h *Handler) settleApps(ctx context.Context, projectID string) error {
	apps, err := h.appsOf(ctx, projectID)
	if err != nil {
		return err
	}
	var errs []error
	for i := range apps {
		if err := h.settleApp(ctx, &apps[i]); err != nil {
			errs = append(errs, fmt.Errorf("teardown: app %s: %w", apps[i].ID, err))
		}
	}
	return errors.Join(errs...)
}

func (h *Handler) settleApp(ctx context.Context, in *appInstance) error {
	ctx, release, ok, err := h.appLock(ctx, in.ID, appLockWait)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("it stayed locked")
	}
	defer release()
	row, err := h.cloud.FindByID(ctx, in.RowID)
	if err != nil {
		return err
	}
	if row != nil {
		a, err := appOfRow(row)
		if err != nil {
			return err
		}
		if a.Status != "DELETING" {
			if err := h.appDeleting(ctx, row, a); err != nil {
				return err
			}
		}
	}
	_, err = h.appDropNames(ctx, in.ProjectID, in.ID, in.RowID)
	return err
}

// appNamesLeft says whether a DNS record of one of the project's apps may still point at an address. It comes after the
// project's zones were given up, with which their records end.
func (h *Handler) appNamesLeft(ctx context.Context, projectID string) (bool, error) {
	apps, err := h.appsOf(ctx, projectID)
	if err != nil {
		return true, err
	}
	left := false
	for _, in := range apps {
		one, err := h.appDropNames(ctx, projectID, in.ID, in.RowID)
		if err != nil {
			return true, err
		}
		left = left || one
	}
	return left, nil
}

// WaitForApps returns when no step that saw the project enabled is at work on one of its apps any more, as
// WaitForLoadBalancers does for theirs: a step can start a server.
func (h *Handler) WaitForApps(ctx context.Context, p *Project) error {
	apps, err := h.appsOf(ctx, p.ID)
	if err != nil {
		return err
	}
	var errs []error
	for _, in := range apps {
		_, release, ok, err := h.appLock(ctx, in.ID, lbLockMaxFor)
		switch {
		case err != nil:
			errs = append(errs, err)
		case !ok:
			errs = append(errs, fmt.Errorf("app %s stayed locked", in.ID))
		default:
			release()
		}
	}
	return errors.Join(errs...)
}
