package project

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

var errPinLost = errors.New("the filter of net0 is not the server's address")

// ReconcileServerPins gives the servers that prov has just listed the filter of their private card back where an attach
// of a public network stopped while it rebuilt it (pve.PinAppNIC says what it writes over). Only a server with an
// address that the platform assigned has one. Workers, balancers and gateways have a filter of another kind and writers
// of their own. A server on which an action runs waits for the next pass.
func ReconcileServerPins(ctx context.Context, db *pgdoc.DB, ps *pve.Service, prov *pve.ServerSyncProvider, serviceID, projectID string) error {
	held, err := NewPublicIPRepo(db).ForProject(ctx, serviceID, projectID)
	if err != nil {
		return err
	}
	addrs := map[string]PublicIP{}
	for _, a := range held {
		if a.NIC == privateNIC && !a.VMGone {
			addrs[a.ServerID] = a
		}
	}
	var errs []error
	for _, vm := range prov.Servers() {
		a, ok := addrs[strconv.Itoa(vm.VMID)]
		if !ok || pve.IsWorkerVM(vm.Tags) || pve.LBOfTags(vm.Tags) != "" || pve.HasTag(vm.Tags, pve.TagGateway) {
			continue
		}
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if err := repairPin(ctx, ps, vm, a); err != nil {
			errs = append(errs, fmt.Errorf("server %d: %w", vm.VMID, err))
		}
	}
	return errors.Join(errs...)
}

func repairPin(ctx context.Context, ps *pve.Service, vm pve.ListedServer, a PublicIP) error {
	// First without the server's lock: nearly every filter is as it should be.
	err := ps.PinAppNIC(ctx, vm.Node, vm.VMID, a.NetworkID, a.IP, func() error { return errPinLost })
	if !errors.Is(err, errPinLost) {
		return err
	}
	work, release, held, err := ps.HoldServer(ctx, vm.VMID, 0)
	if err != nil || !held {
		return err
	}
	defer release()
	return ps.PinAppNIC(work, vm.Node, vm.VMID, a.NetworkID, a.IP, func() error {
		now, err := ps.ResolveVM(work, a.ProjectID, a.ServerID)
		if err == nil && (now == nil || now.Node != vm.Node) {
			err = serverLookupErr(nil)
		}
		return err
	})
}
