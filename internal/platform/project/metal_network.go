package project

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// SetMetalNetwork wires the VNet deletion fence, even when the binding API is off.
func (h *Handler) SetMetalNetwork(s *metal.Store) {
	h.metalNetwork, h.metalWake = s, make(chan struct{}, 1)
}

func (h *Handler) checkMetalVNet(ctx context.Context, serviceID, vnet string) error {
	if h.metalNetwork == nil {
		return nil
	}
	id, err := h.metalNetwork.BlockingNetwork(ctx, serviceID, vnet)
	if err != nil {
		return err
	}
	if id != "" {
		return httpx.NewError(409, 409, "Network change is blocked by Metal lease "+id)
	}
	return nil
}

// BindMetalNetwork is an operator-only offline address hold. It makes read-only
// Proxmox requests while the SDN lock excludes portal network changes, then
// commits the hold only if the same project, provider and network still exist.
func (h *Handler) BindMetalNetwork(ctx context.Context, id string, in metal.NetworkRequest, actor string) (metal.NetworkBinding, bool, error) {
	if err := in.Validate(); err != nil {
		return metal.NetworkBinding{}, false, err
	}
	s := h.metalNetwork
	if s == nil || h.pveFor == nil {
		return metal.NetworkBinding{}, false, httpx.NewError(503, 503, "Metal network binding is unavailable")
	}
	if b, err := s.Network(ctx, id); err == nil {
		if b.NetworkRequest != in {
			return metal.NetworkBinding{}, false, metal.ErrConflict
		}
		return b, false, nil
	} else if !errors.Is(err, metal.ErrNotFound) {
		return metal.NetworkBinding{}, false, err
	}
	l, err := s.Lease(ctx, id)
	if err != nil {
		return metal.NetworkBinding{}, false, err
	}
	if l.ProjectID != in.ProjectID || l.Generation != in.Generation || l.Revision != in.Revision || l.State != metal.Reserved {
		return metal.NetworkBinding{}, false, metal.ErrConflict
	}
	m, err := s.Machine(ctx, l.MachineID)
	if err != nil {
		return metal.NetworkBinding{}, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, SDNRequestWait+20*time.Second)
	defer cancel()
	ctx, unlock, err := h.lockSDN(ctx, ctx, SDNRequestWait)
	if err != nil {
		return metal.NetworkBinding{}, false, err
	}
	defer unlock()
	pool, current, err := h.metalPool(ctx, in, m.Identity)
	if err != nil {
		return metal.NetworkBinding{}, false, err
	}
	if !pool.Offers(in.IP) {
		return metal.NetworkBinding{}, false, metal.ErrConflict
	}
	shown, err := h.shownAddresses(ctx, in.ServiceID, pool.ID)
	if err != nil {
		return metal.NetworkBinding{}, false, err
	}
	if slices.ContainsFunc(shown, func(a pve.GuestAddress) bool { return a.IP == in.IP }) {
		return metal.NetworkBinding{}, false, metal.ErrAddressTaken
	}
	return s.BindNetwork(ctx, id, in, pool.Gateway, actor, current)
}

// metalPool checks the live network for a machine at m, under the SDN lock, and answers its addresses. in needs no
// address yet; without a CIDR it is the first subnet. current repeats, in the transaction that takes an address, what
// the database can tell.
func (h *Handler) metalPool(ctx context.Context, in metal.NetworkRequest, m metal.Identity) (pool externalservice.PVEPublicNetwork, current func(context.Context) error, err error) {
	proj, err := h.svc.GetProjectByID(ctx, in.ProjectID)
	if err != nil {
		return pool, nil, err
	}
	es, err := h.esSvc.Get(ctx, in.ServiceID)
	if err != nil {
		return pool, nil, err
	}
	if !h.metalProviderOK(proj, es, m.Site) {
		return pool, nil, metal.ErrConflict
	}
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, in.ServiceID, in.VNet)
	if err != nil {
		return pool, nil, err
	}
	if !metalNetworkRowOK(row, in.ProjectID, m.Site) {
		return pool, nil, metal.ErrConflict
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return pool, nil, httpx.NewError(503, 503, "Metal network readback is unavailable")
	}
	if in.CIDR == "" {
		if in.CIDR, _, _, _, _, err = ps.VnetStaticPoolFor(ctx, in.VNet, ""); err != nil {
			return pool, nil, pveVolumeErr(err)
		}
	}
	if !metalSubnetEligible(es.PVENetworkConfig(), in) {
		return pool, nil, metal.ErrConflict
	}
	if err := h.checkMetalNetwork(ctx, es, ps, in, m, false); err != nil {
		return pool, nil, err
	}
	cidr, gw, first, last, static, err := ps.VnetStaticPoolFor(ctx, in.VNet, in.CIDR)
	if err != nil {
		return pool, nil, pveVolumeErr(err)
	}
	if !static || cidr != in.CIDR {
		return pool, nil, metal.ErrConflict
	}
	pool = externalservice.PVEPublicNetwork{ID: in.VNet, CIDR: cidr, Gateway: gw, Ranges: []string{first + "-" + last}}
	return pool, func(ctx context.Context) error {
		p, err := h.svc.repo.findForUpdate(ctx, in.ProjectID)
		if err != nil {
			return err
		}
		var raw externalservice.ExternalService
		found, err := h.cloud.DB().C("externalService").GetForUpdate(ctx, in.ServiceID, &raw)
		if err != nil {
			return err
		}
		if !found || !h.metalProviderOK(p, &raw, m.Site) || es.ObservationGeneration == "" ||
			externalservice.RawPVEObservationGeneration(&raw) != es.ObservationGeneration || !reflect.DeepEqual(raw.PVENetworkConfig(), es.PVENetworkConfig()) {
			return metal.ErrConflict
		}
		var now cloud.CloudResource
		found, err = h.cloud.DB().C("cloudResource").GetForUpdate(ctx, row.ID, &now)
		if err != nil {
			return err
		}
		if !found || !metalNetworkRowOK(&now, in.ProjectID, m.Site) || now.ServiceID != in.ServiceID || now.ExternalID != in.VNet {
			return metal.ErrConflict
		}
		return nil
	}, nil
}

func metalSubnetEligible(cfg externalservice.PVENetwork, in metal.NetworkRequest) bool {
	// Same CIDR bounds as a portal-created tenant network, not a public network.
	if cfg.Isolation != pve.IsolationEVPN || in.CIDR == "" {
		return false
	}
	if _, err := pvePickCIDR(in.CIDR, cfg.CIDRPool, nil); err != nil {
		return false
	}
	for _, pub := range cfg.PublicNetworks {
		if pub.ID == in.VNet {
			return false
		}
	}
	return true
}

func (h *Handler) metalProviderOK(proj *Project, es *externalservice.ExternalService, site string) bool {
	if proj == nil || es == nil || proj.Status != StatusEnabled || !proj.HasService(es.ID) || !es.IsProxmox() ||
		(es.Status != externalservice.StatusPublic && es.Status != externalservice.StatusPrivate) || h.pveRegion(proj, es) != site || es.PVERegionInEffect(h.defaultRegion) != site {
		return false
	}
	_, gone := es.DataGoneSince()
	return !gone
}

func metalNetworkRowOK(row *cloud.CloudResource, projectID, site string) bool {
	return row != nil && row.ProjectID == projectID && row.Region == site && row.Type == cloud.TypeNetwork
}
