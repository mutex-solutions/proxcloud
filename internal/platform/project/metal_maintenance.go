package project

import (
	"context"
	"errors"
	"fmt"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

func (h *Handler) metalProvider(ctx context.Context) (*externalservice.ExternalService, *pve.Service, error) {
	if h.metalNetwork == nil || h.metalSite == nil || h.pveFor == nil {
		return nil, nil, errors.New("Metal maintenance is not configured")
	}
	es, err := h.esSvc.Get(ctx, h.metalSite.ServiceID)
	if errors.Is(err, externalservice.ErrNotFound) || err == nil && !es.IsProxmox() {
		return nil, nil, fmt.Errorf("%w: serviceId of the site file is not a Proxmox provider", metal.ErrConflict)
	}
	if err != nil {
		return nil, nil, err
	}
	ps, err := h.pveFor(es)
	return es, ps, err
}

// CheckMetalMachine refuses a machine whose node was not qualified with the setup it has now.
func (h *Handler) CheckMetalMachine(ctx context.Context, m metal.Machine) error {
	es, ps, err := h.metalProvider(ctx)
	if err != nil {
		return err
	}
	return h.checkMetalQualified(ctx, es, ps, m.Identity, false)
}

// MetalMaintenancePort is the port VM of a machine that no project has. Its other side is the service network n, with
// the install services as the only peers. A port that exists is closed and deleted as it was recorded, also after the
// site file changed; it opens only while nothing did.
func (h *Handler) MetalMaintenancePort(ctx context.Context, n metal.ServiceNetwork, m metal.Machine, hold metal.Maintenance, off func(context.Context) error) (*pve.MetalPort, error) {
	_, ps, err := h.metalProvider(ctx)
	if err != nil {
		return nil, err
	}
	w, id := h.metalSite, m.Identity
	want := pve.MetalPortSpec{LeaseID: m.ID, Generation: hold.Generation, ServiceID: w.ServiceID, Node: id.ProxmoxNode, ClusterCA: ps.C.ClusterCAFingerprint(ctx, id.ProxmoxNode),
		Template: w.PortTemplate, Storage: w.PortStorage, WireBridge: w.Bridge, WireVLAN: id.WireVLAN, MAC: id.DataMAC, MTU: w.MTU,
		VNet: n.Bridge, CIDR: n.CIDR.String(), IP: hold.Address, Gateway: n.Gateway.String()}
	if want.ClusterCA == "" {
		return nil, fmt.Errorf("node %s does not answer with its cluster certificate", id.ProxmoxNode)
	}
	p := &pve.MetalPort{Service: ps, MetalPortSpec: want, Journal: h.metalNetwork.MaintenanceJournal(hold), Maintenance: &n.MetalMaintenance}
	recorded, err := p.Journal.PortIdentity(ctx, m.ID)
	if err != nil {
		return nil, err
	}
	if recorded != nil {
		p.MetalPortSpec = recorded.MetalPortSpec
	}
	p.Admit = func(ctx context.Context) error {
		if p.MetalPortSpec != want {
			return fmt.Errorf("%w: the site file or the Proxmox cluster changed after the port VM was made", metal.ErrConflict)
		}
		if err := h.metalNetwork.CheckMaintenance(ctx, hold); err != nil {
			return err
		}
		if err := h.CheckMetalMachine(ctx, m); err != nil {
			return err
		}
		return off(ctx)
	}
	return p, nil
}

// rentalPort shares the port VM of a delivered rental with the port controller: one of the two changes it at a time.
type rentalPort struct {
	*pve.MetalPort
	h *Handler
}

func (p rentalPort) SetStage(ctx context.Context, stage string) error {
	return p.h.withMetalPort(ctx, p.LeaseID, func(ctx context.Context) error { return p.MetalPort.SetStage(ctx, stage) })
}

func (p rentalPort) Delete(ctx context.Context) error {
	_, err := p.h.metalNetwork.Port(ctx, p.LeaseID)
	if errors.Is(err, metal.ErrNotFound) { // never delivered: the controller does not know it
		return p.MetalPort.Delete(ctx)
	}
	if err != nil {
		return err
	}
	return p.h.deleteMetalPort(ctx, p.LeaseID)
}

// MetalRentalPort is the port VM of a rental, between its machine and the network of its project. The machine job opens
// it with the checks of an operator's attach, once the machine is installed and off. From the delivery to the return the
// port controller watches it.
func (h *Handler) MetalRentalPort(ctx context.Context, b metal.NetworkBinding, off func(context.Context) error) (metal.CustomerPort, error) {
	p, err := h.metalPort(ctx, b.LeaseID)
	if err != nil {
		return nil, err
	}
	p.Admit = func(ctx context.Context) error {
		if err := h.metalNetwork.CheckRental(ctx, b); err != nil {
			return err
		}
		if err := h.checkMetalPort(ctx, p, false); err != nil {
			return err
		}
		return off(ctx)
	}
	return rentalPort{p, h}, nil
}
