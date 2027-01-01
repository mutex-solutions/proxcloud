package project

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const serverSpeedCollection = "server_network_speeds"

type serverSpeed struct {
	ID        string    `json:"id"` // <serviceId>/<vmid>
	ServiceID string    `json:"serviceId"`
	ProjectID string    `json:"projectId"`
	ServerID  string    `json:"serverId"`
	VMUUID    string    `json:"vmUuid"`
	Mbps      int       `json:"mbps"`
	By        string    `json:"by"`
	At        time.Time `json:"at"`
}

func speedStore(db *pgdoc.DB) *pgdoc.Store { return db.C(serverSpeedCollection) }

func speedID(serviceID, serverID string) string { return serviceID + "/" + serverID }

func (s serverSpeed) matches(projectID, vmUUID string) bool {
	return vmUUID != "" && s.VMUUID == vmUUID && s.ProjectID == projectID
}

func (s serverSpeed) deleteFilter() pgdoc.M {
	return pgdoc.M{"_id": s.ID, "serviceId": s.ServiceID, "projectId": s.ProjectID, "vmUuid": s.VMUUID, "at": s.At}
}

func speedOf(speeds map[string]int, slug string) *int {
	if mbps, ok := speeds[slug]; ok {
		return &mbps
	}
	return nil
}

// NetworkSpeeds supplies the server's own speed, or the speed of its tagged flavor.
func NetworkSpeeds(db *pgdoc.DB, flavors *pveflavor.Repo, serviceID string) func(context.Context) (pve.SpeedLookup, error) {
	return func(ctx context.Context) (pve.SpeedLookup, error) {
		speeds, err := flavors.Speeds(ctx)
		if err != nil {
			return nil, err
		}
		var records []serverSpeed
		if err := speedStore(db).Find(ctx, pgdoc.M{"serviceId": serviceID}, &records); err != nil {
			return nil, err
		}
		if len(speeds) == 0 && len(records) == 0 {
			return nil, nil
		}
		own := make(map[string]serverSpeed, len(records))
		for _, rec := range records {
			own[rec.ID] = rec
		}
		return func(projectID string, vmid int, vmUUID, tags string) *int {
			if rec := own[speedID(serviceID, strconv.Itoa(vmid))]; rec.matches(projectID, vmUUID) {
				return &rec.Mbps
			}
			return speedOf(speeds, pve.FlavorOfTags(tags))
		}, nil
	}
}

// ServerNetworkSpeed is the operator's view of a server's policy and the last reading from its cards.
type ServerNetworkSpeed struct {
	Mode        string     `json:"mode"`
	Mbps        *int       `json:"mbps,omitempty"`
	FlavorMbps  *int       `json:"flavorMbps,omitempty"`
	AppliedMbps *int       `json:"appliedMbps,omitempty"`
	Applied     bool       `json:"applied"`
	By          string     `json:"by,omitempty"`
	At          *time.Time `json:"at,omitempty"`
	record      *serverSpeed
}

func (s ServerNetworkSpeed) withObservation(observed string) ServerNetworkSpeed {
	s.AppliedMbps = nil
	if n, err := strconv.Atoi(observed); err == nil && s.Mbps != nil {
		s.AppliedMbps = &n
	}
	s.Applied = s.Mbps == nil || observed == "none" || s.AppliedMbps != nil && *s.AppliedMbps == *s.Mbps
	return s
}

func (s ServerNetworkSpeed) withPolicy(rec *serverSpeed) ServerNetworkSpeed {
	s.record = rec
	s.Mode, s.Mbps, s.By, s.At = "flavor", s.FlavorMbps, "", nil
	if rec != nil {
		s.Mode, s.Mbps, s.By, s.At = "own", &rec.Mbps, rec.By, &rec.At
		if rec.Mbps == 0 {
			s.Mode = "unlimited"
		}
	}
	return s
}

// ReadServerSpeed uses the supplied flavor (the row's on GET, the live tag on PUT) and the row's cached observation.
func ReadServerSpeed(ctx context.Context, db *pgdoc.DB, flavors *pveflavor.Repo, row *cloud.CloudResource, slug string) (ServerNetworkSpeed, error) {
	var status ServerNetworkSpeed
	speeds, err := flavors.Speeds(ctx)
	if err != nil {
		return status, err
	}
	status.FlavorMbps = speedOf(speeds, slug)
	var rec *serverSpeed
	if uuid, _ := row.Data["pveUUID"].(string); uuid != "" {
		var stored serverSpeed
		found, err := speedStore(db).Get(ctx, speedID(row.ServiceID, row.ExternalID), &stored)
		if err != nil {
			return status, err
		}
		if found && stored.ServiceID == row.ServiceID && stored.matches(row.ProjectID, uuid) {
			rec = &stored
		}
	}
	observed, _ := row.Data["pveNetworkSpeed"].(string)
	return status.withPolicy(rec).withObservation(observed), nil
}

// SetServerSpeed saves the requested policy under the caller's server admission lock. The sync can finish an apply that fails.
func SetServerSpeed(ctx context.Context, db *pgdoc.DB, ps *pve.Service, row *cloud.CloudResource, vmid, mbps int, uuid, by string, before ServerNetworkSpeed) (after ServerNetworkSpeed, observed string, changed bool, err error) {
	if before.record == nil || before.record.Mbps != mbps {
		rec := &serverSpeed{
			ID: speedID(row.ServiceID, row.ExternalID), ServiceID: row.ServiceID, ProjectID: row.ProjectID,
			ServerID: row.ExternalID, VMUUID: uuid, Mbps: mbps, By: by, At: time.Now().UTC(),
		}
		// Serialize the save with the project status change so teardown cannot leave a late override behind.
		// ReadServerSpeed has already opened the override collection outside this transaction.
		if err := db.WithTx(ctx, func(ctx context.Context) error {
			proj, err := NewRepo(db).findForUpdate(ctx, row.ProjectID)
			if err != nil {
				return err
			}
			if proj == nil || proj.Deleting() {
				return ErrProjectDeleting
			}
			return speedStore(db).Upsert(ctx, rec.ID, rec)
		}); err != nil {
			return before, "", false, err
		}
		after, changed = before.withPolicy(rec), true
	} else {
		after = before
	}
	observed, applyErr := ps.ApplyNetworkSpeed(ctx, row.ProjectID, vmid, uuid, &mbps)
	if observed != "" {
		after = after.withObservation(observed)
	}
	if applyErr != nil {
		slog.Warn("network speed: override saved; apply pending", "server", row.ID, "err", applyErr)
		after.Applied = false
	}
	return after, observed, changed, nil
}

// InheritServerSpeed removes a matching record only after the inherited rate has taken effect. If removal fails, the
// record still wins and the sync restores its rate. With no record and no managed flavor, leave manual rates alone.
func InheritServerSpeed(ctx context.Context, db *pgdoc.DB, ps *pve.Service, row *cloud.CloudResource, vmid int, uuid string, before ServerNetworkSpeed) (after ServerNetworkSpeed, observed string, changed bool, err error) {
	var want *int
	if before.record != nil {
		want = before.FlavorMbps
		if want == nil {
			want = new(int)
		}
	}
	observed, err = ps.ApplyNetworkSpeed(ctx, row.ProjectID, vmid, uuid, want)
	if err != nil {
		return before, "", false, httpx.NewError(http.StatusConflict, http.StatusConflict, "The inherited network speed could not be applied. Try again").WithCause(err)
	}
	if before.record != nil {
		removed, err := speedStore(db).DeleteOne(ctx, before.record.deleteFilter())
		if err != nil {
			return before, "", false, err
		}
		if !removed {
			return before, "", false, &pve.ConflictError{Msg: "The server's network speed changed. Try again"}
		}
	}
	return before.withPolicy(nil).withObservation(observed), observed, before.record != nil, nil
}

// ReconcileServerSpeedRecords forgets overrides only when the inventory proves their VM gone.
func ReconcileServerSpeedRecords(ctx context.Context, db *pgdoc.DB, prov *pve.ServerSyncProvider, serviceID, projectID string) error {
	var records []serverSpeed
	if err := speedStore(db).Find(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID}, &records); err != nil || len(records) == 0 {
		return err
	}
	var errs []error
	for _, rec := range records {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		vmid, err := strconv.Atoi(rec.ServerID)
		if err != nil || vmid <= 0 || !prov.ProvesVMGone(ctx, vmid, rec.VMUUID) {
			continue
		}
		if _, err := speedStore(db).DeleteOne(ctx, rec.deleteFilter()); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
