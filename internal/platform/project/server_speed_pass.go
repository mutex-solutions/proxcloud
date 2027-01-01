package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// serverSpeedTimeout bounds the change of one server. A var for tests.
var serverSpeedTimeout = 30 * time.Second

// ReconcileNetworkSpeeds gives the servers that prov has just listed the speed of their flavor where a card differs. It
// stores nothing: what a pass leaves out (a server that is busy or being rebuilt, a worker that is not running, whose card
// can still be written by its cluster) the next one finds again.
func ReconcileNetworkSpeeds(ctx context.Context, db *pgdoc.DB, ps *pve.Service, prov *pve.ServerSyncProvider, serviceID, projectID string) error {
	if ps.NetworkSpeeds == nil {
		return nil
	}
	lookup, err := ps.NetworkSpeeds(ctx)
	if err != nil || lookup == nil {
		return err
	}
	servers := prov.Servers()
	var errs []error
	for i, first := 0, rand.Int(); i < len(servers); i++ { // from a random one: a server that hangs does not always cost the same others their turn
		vm := servers[(first%len(servers)+i)%len(servers)]
		want := lookup(projectID, vm.VMID, vm.UUID, vm.Tags)
		if want == nil || vm.Speed == "none" || vm.Speed == strconv.Itoa(*want) || pve.IsWorkerVM(vm.Tags) && !vm.Running {
			continue
		}
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if err := followNetworkSpeed(ctx, db, ps, vm, serviceID, projectID); err != nil {
			errs = append(errs, fmt.Errorf("server %d: %w", vm.VMID, err))
		}
	}
	return errors.Join(errs...)
}

func followNetworkSpeed(ctx context.Context, db *pgdoc.DB, ps *pve.Service, vm pve.ListedServer, serviceID, projectID string) error {
	work, release, held, err := ps.HoldServer(ctx, vm.VMID, 0)
	if err != nil || !held {
		return err
	}
	defer release()
	if rebuilding, err := db.C("pveServerRebuild").Exists(work, pgdoc.M{"serviceId": serviceID, "externalId": strconv.Itoa(vm.VMID)}); err != nil || rebuilding {
		return err
	}
	// The sync read the project before its inventory: it may be suspended, detached or gone by now.
	if p, err := NewRepo(db).FindByID(work, projectID); err != nil || p == nil || !p.IsEnabled() || !p.HasService(serviceID) {
		return err
	}
	work, cancel := context.WithTimeout(work, serverSpeedTimeout) // not of the lock: its release needs time of its own
	defer cancel()
	now, err := ps.ApplyNetworkSpeed(work, projectID, vm.VMID, vm.UUID, nil)
	if err == nil && now != vm.Speed { // the same: left alone after all
		slog.Info("network speed: a server follows its flavor", "project", projectID, "serviceId", serviceID, "vmid", vm.VMID, "from", vm.Speed, "to", now)
	}
	return err
}
