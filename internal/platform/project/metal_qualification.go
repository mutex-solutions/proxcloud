package project

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// SetMetalSite names the one location whose wire this portal may use.
func (h *Handler) SetMetalSite(w metal.Wiring) { h.metalSite = &w }

// QualifyMetalNode records that the operator tested the wire on a node, together with the setup the node has now. The
// setup is read here, never taken from the caller.
func (h *Handler) QualifyMetalNode(ctx context.Context, in metal.QualificationRequest, actor string) (metal.Qualification, error) {
	if err := in.Validate(); err != nil {
		return metal.Qualification{}, err
	}
	if h.metalNetwork == nil || h.metalSite == nil || h.pveFor == nil || h.idempotencyMAC == nil {
		return metal.Qualification{}, httpx.NewError(503, 503, "Metal qualification is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	es, err := h.esSvc.Get(ctx, h.metalSite.ServiceID)
	if err != nil && !errors.Is(err, externalservice.ErrNotFound) {
		return metal.Qualification{}, err
	}
	if err != nil || !es.IsProxmox() || es.PVERegionInEffect(h.defaultRegion) != h.metalSite.Site {
		return metal.Qualification{}, fmt.Errorf("%w: serviceId of the site file is not a Proxmox provider in region %s", metal.ErrConflict, h.metalSite.Site)
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return metal.Qualification{}, httpx.NewError(503, 503, "Metal node readback is unavailable")
	}
	setup, err := h.metalSetup(ctx, es, ps, in.Node)
	if err != nil {
		return metal.Qualification{}, err
	}
	// A restart or a change between the reads above would leave a setup that never existed as a whole.
	again, err := h.metalSetup(ctx, es, ps, in.Node)
	if err != nil {
		return metal.Qualification{}, err
	}
	if why := setup.Drift(again); why != "" {
		return metal.Qualification{}, fmt.Errorf("%w: %s while it was read: test node %s again", metal.ErrConflict, why, in.Node)
	}
	return h.metalNetwork.Qualify(ctx, in, setup, actor)
}

// checkMetalQualified is the gate before a machine's wire gets a use on its node: the node is of the configured site
// and provider, and was qualified with the setup it has at this moment. For the port of a delivered machine a restart of
// the node alone does not count.
func (h *Handler) checkMetalQualified(ctx context.Context, es *externalservice.ExternalService, ps *pve.Service, m metal.Identity, delivered bool) error {
	if h.metalSite == nil || es.ID != h.metalSite.ServiceID || m.Site != h.metalSite.Site {
		return fmt.Errorf("%w: the machine is not at the site and provider of the Metal site file", metal.ErrConflict)
	}
	now, err := h.metalSetup(ctx, es, ps, m.ProxmoxNode)
	if err != nil {
		return err
	}
	return h.metalNetwork.CheckQualified(ctx, m.ProxmoxNode, now, delivered)
}

func (h *Handler) metalSetup(ctx context.Context, es *externalservice.ExternalService, ps *pve.Service, node string) (metal.Setup, error) {
	n, err := ps.MetalNode(ctx, node, h.metalSite.Bridge)
	if err != nil {
		return metal.Setup{}, pveVolumeErr(err)
	}
	mac := hmac.New(sha256.New, h.idempotencyMAC) // the one key of the handler that comes from the encryption key
	mac.Write([]byte("metal-bridge-options\x00" + n.BridgeOptions))
	return metal.Setup{Wiring: *h.metalSite, ProviderRevision: es.ObservationGeneration, ClusterCA: n.ClusterCA,
		BridgeConfig: n.Bridge, BridgeOptionsMAC: hex.EncodeToString(mac.Sum(nil)), Packages: n.Packages, BootedAt: n.BootedAt}, nil
}
