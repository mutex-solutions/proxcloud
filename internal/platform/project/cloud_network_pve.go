package project

// cloud_network_pve.go — the Proxmox NETWORK write leg: user-facing L3
// self-service (name + CIDR-or-auto + DHCP + SNAT), the sdn-apply serialization
// lock, CIDR auto-carving, and the public-NIC attach/detach server actions.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// SetSDNLock wires the platform-wide sdn-apply lock (nil = proxmox network
// writes are unavailable — apply MUST be serialized).
func (h *Handler) SetSDNLock(l *lock.ShedLock) { h.sdnLock = l }

// SDNApplyLockName serializes PUT /cluster/sdn platform-wide: it is global + async
// on the PVE side, and two network reloads at once on a node collide (pve/sdn.go).
const SDNApplyLockName = "sdn-apply"

// SDNApplyMaxFor is the lock's lease: a holder extends it while it works
// (ShedLock.HoldWork), and after a crashed one the next apply waits this long at most.
const SDNApplyMaxFor = 3 * time.Minute

const (
	// SDNRequestWait is how long a request waits for the sdn-apply lock before its 409: an apply takes 10 to 40 seconds,
	// and a proxy in front commonly ends an answer after 60.
	SDNRequestWait = 20 * time.Second
	// SDNJobWait is the same for work nobody waits for. Longer than the lease, so a holder that crashed is outlasted.
	SDNJobWait = 4 * time.Minute

	sdnLockPoll = 250 * time.Millisecond
)

// HoldSDN takes the sdn-apply lock, for every caller there is. It waits for at most wait, and no longer than asker lasts;
// ok is false when the lock stayed taken. Nothing is staged and no database connection is held meanwhile. ctx is the
// work's: it carries the statement that takes the lock too, so an asker that leaves at that moment leaves no lock behind.
//
// There is no queue. Everyone who waits, on any replica, asks four times a second, and the first to ask after a release
// gets the lock: chance decides, not who came first. All ask equally often, so a request and a project's deletion have the
// same chance each time and nobody is passed over for ever; who runs out of time tries again (Retry-After, the next sweep).
func HoldSDN(ctx, asker context.Context, l *lock.ShedLock, wait time.Duration) (work context.Context, release func(), ok bool, err error) {
	for end := time.Now().Add(wait); ; {
		work, release, ok, err = l.HoldWork(ctx, SDNApplyLockName, SDNApplyMaxFor, 0)
		if err != nil || ok || !time.Now().Before(end) {
			return work, release, ok, err
		}
		select {
		case <-asker.Done():
		case <-time.After(sdnLockPoll):
		}
		if asker.Err() != nil {
			return nil, nil, false, nil
		}
	}
}

// errNetworkBusy answers a network change that found the sdn-apply lock taken for all of its wait. Every request takes the
// lock before it stages anything, so nothing was changed and the same request can be sent again: Retry-After says when.
var errNetworkBusy = httpx.NewError(http.StatusConflict, http.StatusConflict, "Another network change is being applied — retry in a moment").WithRetryAfter(5)

// lockSDN is HoldSDN with the answer of a request: still busy after wait → 409 (errNetworkBusy).
func (h *Handler) lockSDN(ctx, asker context.Context, wait time.Duration) (context.Context, func(), error) {
	if h.sdnLock == nil {
		return nil, nil, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "network service not configured")
	}
	work, release, ok, err := HoldSDN(ctx, asker, h.sdnLock, wait)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, errNetworkBusy
	}
	return work, release, nil
}

// withSDNLock runs fn, which stages a change on ps and applies it, under the sdn-apply lock; busy → 409. While the
// site's network changes are paused (pve.BeforeApply) fn does not run: nothing is staged, 409. client is the request's own
// context: it ends the wait and not the work. What the caller read before may have changed while it waited.
func (h *Handler) withSDNLock(ctx, client context.Context, w http.ResponseWriter, ps *pve.Service, fn func(context.Context) error) bool {
	ctx, unlock, err := h.lockSDN(ctx, client, SDNRequestWait)
	if err != nil {
		h.fail(w, err)
		return false
	}
	defer unlock()
	if err = ps.BeforeApply(ctx); err == nil {
		err = fn(ctx)
	}
	if err != nil {
		// Validation done under the lock (CIDR checks) keeps its own status.
		var he *httpx.HTTPError
		if !errors.As(err, &he) {
			he = pveVolumeErr(err)
		}
		h.fail(w, he)
		return false
	}
	return true
}

// pveNetFlags reads enableDhcp and snat of a network or subnet request for a zone of this kind. Both default to on,
// except in a VLAN zone: Proxmox runs no DHCP and does no SNAT on a bare VLAN (the site's router serves it), so both are
// off there and asking for either is a 400 rather than an answer that says yes and a network that does not. The same
// for DHCP in any zone without a DHCP server (zoneDHCP, pve.ZoneDHCP: an EVPN zone, a simple zone made without it):
// Proxmox hands out no address there and the platform assigns them.
func pveNetFlags(zoneKind string, zoneDHCP bool, data map[string]any) (dhcp, snat bool, herr *httpx.HTTPError) {
	vlan := zoneKind == "vlan"
	dhcp, snat = zoneDHCP && !vlan, !vlan
	if v, ok := data["enableDhcp"].(bool); ok {
		dhcp = v
	}
	if v, ok := data["snat"].(bool); ok {
		snat = v
	}
	if vlan && (dhcp || snat) {
		return false, false, httpx.BadRequest("This provider's networks are VLANs of the site: Proxmox gives them no DHCP and no outbound NAT (SNAT). " +
			"Leave enableDhcp and snat out or send false; addresses are static and the site's router is the gateway")
	}
	if dhcp && !zoneDHCP {
		return false, false, httpx.BadRequest("This provider's network zone has no DHCP server in Proxmox, so a network there cannot have DHCP. " +
			"Leave enableDhcp out or send false; servers get a fixed address that the platform assigns")
	}
	return dhcp, snat, nil
}

func customerGatewayErr(es *externalservice.ExternalService, network externalservice.PVENetwork) *httpx.HTTPError {
	zone, ok := network.Zones[network.DefaultZone]
	if !network.CustomerGateway || !ok || zone.Type() != "evpn" || network.Isolation != pve.IsolationShared {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "This provider does not offer networks with your own gateway server")
	}
	if egressRefused(es) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "The site firewall is not enforcing its rules. Ask the operator to fix it before creating a network with your own gateway server")
	}
	return nil
}

// pveCreateNetwork handles POST /project/{id}/cloud {type:NETWORK} on a proxmox
// provider. Body: {name, cidr?, gatewayMode?, enableDhcp?, snat?} — cidr blank auto-carves a
// /24 from the provider's cidrPool; a given cidr must sit inside the pool and
// overlap no subnet on the cluster (any project). client: see withSDNLock.
func (h *Handler) pveCreateNetwork(client context.Context, w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, data map[string]any) {
	ctx := context.WithoutCancel(r.Context()) // see pveCreate
	name := strAny(data["name"])
	if name == "" {
		h.fail(w, httpx.BadRequest("name is required"))
		return
	}
	if strings.ContainsAny(name, ":;") {
		h.fail(w, httpx.BadRequest("name must not contain ':' or ';'"))
		return
	}
	if herr := sgText("name", name, 256); herr != nil {
		h.fail(w, herr)
		return
	}
	if !pve.ValidNetworkName(proj.ID, name) {
		h.fail(w, httpx.BadRequest("name is too long. A name of up to 40 characters always fits"))
		return
	}
	mode, set := data["gatewayMode"]
	if set && mode != "platform" && mode != "customer" {
		h.fail(w, httpx.BadRequest("gatewayMode must be platform or customer"))
		return
	}
	customerGateway := mode == "customer"
	netCfg := es.PVENetworkConfig()
	if customerGateway {
		if herr := customerGatewayErr(es, netCfg); herr != nil {
			h.fail(w, herr)
			return
		}
		if data["snat"] == true || data["enableDhcp"] == true {
			h.fail(w, httpx.BadRequest("A network with your own gateway server cannot use platform SNAT or DHCP. Leave snat and enableDhcp out or send false"))
			return
		}
	}
	zone, ok := netCfg.Zones[netCfg.DefaultZone]
	if !ok {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "No network zone is configured on this provider")
		return
	}
	release, herr := h.holdPVEGrowth(ctx, proj, es, pveQuotaDemand{Networks: 1})
	if herr != nil {
		h.fail(w, herr)
		return
	}
	defer release()
	ps, ok2 := h.pveService(w, es)
	if !ok2 {
		return
	}
	requested := strAny(data["cidr"])
	live := zone
	if netCfg.Isolation == pve.IsolationEVPN {
		// the network goes into the project's own EVPN zone, whatever the default zone is
		live = pve.ZoneConfig{Key: pve.ZoneIDFor(proj.ID), Kind: "evpn"}
	}
	var zoneDHCP, dhcp, snat bool
	if !customerGateway {
		var err error
		zoneDHCP, err = ps.ZoneDHCP(ctx, live)
		if err != nil {
			h.fail(w, pveVolumeErr(err))
			return
		}
		dhcp, snat, herr = pveNetFlags(live.Kind, zoneDHCP, data)
		if herr != nil {
			h.fail(w, herr)
			return
		}
	}
	var result *pve.NetworkResult
	stillWanted := h.stillWanted(proj.ID)
	okRun := h.withSDNLock(ctx, client, w, ps, func(ctx context.Context) error {
		// The project's teardown may have had the lock before: nothing would remove a network made after it.
		if stillWanted != nil {
			if err := stillWanted(ctx); err != nil {
				return err
			}
		}
		if customerGateway {
			// The operator may have switched the feature off while we waited for the lock.
			current, err := h.esSvc.Get(ctx, es.ID)
			if err != nil {
				return err
			}
			if current.ObservationGeneration != es.ObservationGeneration {
				return httpx.NewError(409, 409, "The provider changed. Retry the network creation")
			}
			es, netCfg = current, current.PVENetworkConfig()
			if herr := customerGatewayErr(es, netCfg); herr != nil {
				return herr
			}
			zone = netCfg.Zones[netCfg.DefaultZone]
			live = zone
			// EnsureZone leaves an existing zone as it is, even if it differs from the provider's settings.
			zones, err := ps.C.ListSDNZones(ctx)
			if err != nil {
				return err
			}
			for _, z := range zones {
				if z.Zone == zone.Key && (z.Type != "evpn" || z.DHCP != "") {
					return httpx.NewError(409, 409, "A network with your own gateway server needs an EVPN zone without DHCP. Ask the operator to check the default zone")
				}
			}
		}
		// CIDR pick under the lock: the live subnet list then includes every staged
		// network, so two concurrent creates cannot land on the same range.
		used, err := ps.NetworkCIDRsForCreate(ctx, proj.ID, live)
		if err != nil {
			return err
		}
		cidr, herr := pvePickCIDR(requested, netCfg.CIDRPool, used)
		if herr != nil {
			return herr
		}
		markCreateDispatch(ctx, es.ID, cloud.TypeNetwork, "")
		if netCfg.Isolation == pve.IsolationEVPN {
			if zone, err = ps.EnsureProjectZone(ctx, proj.ID, zone, netCfg.EVPNController); err != nil {
				return fmt.Errorf("ensure project zone: %w", err)
			}
		} else if err := ps.EnsureZone(ctx, zone); err != nil {
			return fmt.Errorf("ensure zone: %w", err)
		}
		res, err := ps.CreateNetwork(ctx, pve.CreateNetworkReq{
			ProjectID: proj.ID, Name: name, Zone: zone, CIDR: cidr, DHCP: dhcp, SNAT: snat, CustomerGateway: customerGateway,
		})
		if err != nil {
			return err
		}
		// A new network's subnet is allowed to its project before it goes live.
		markCreateDispatch(ctx, es.ID, cloud.TypeNetwork, res.Vnet)
		if err := ps.ReconcileIsolation(ctx, proj.ID, netCfg.CIDRPool, netCfg.BlockedCIDRs, netCfg.SandboxCIDRs, es.PVESandboxEndpoints()...); err != nil {
			_ = ps.DeleteNetwork(ctx, proj.ID, res.Vnet)
			return fmt.Errorf("isolation: %w", err)
		}
		result = res
		if err := ps.ApplyAndWait(ctx); err != nil {
			// Take the vnet out of the SDN config again. An apply whose task failed had committed it, so the removal is
			// applied too. One that never started committed nothing, and one of unknown end (it hangs, or Proxmox stopped
			// answering) may still reload the nodes, where a second reload fails: the next apply removes the vnet.
			_ = ps.DeleteNetwork(ctx, proj.ID, res.Vnet)
			_ = ps.ReconcileIsolation(ctx, proj.ID, netCfg.CIDRPool, netCfg.BlockedCIDRs, netCfg.SandboxCIDRs, es.PVESandboxEndpoints()...)
			if errors.As(err, new(*pve.TaskFailedError)) {
				_ = ps.ApplyAndWait(ctx)
			}
			return fmt.Errorf("apply: %w", err)
		}
		return nil
	})
	if !okRun {
		return
	}
	now := time.Now().UTC()
	cr := &cloud.CloudResource{
		ServiceID: es.ID, Region: h.pveRegion(proj, es), ProjectID: proj.ID,
		Type: cloud.TypeNetwork, ExternalID: result.Vnet,
		Data: pve.NetworkData(result.Vnet, name, zone.Key, map[string]any{
			"cidr": result.CIDR, "gateway": result.Gateway, "snat": snat, "dhcp": dhcp,
			"staticPool": !zoneDHCP, "subnets": []any{result.CIDR},
			// The Subnets tab reads this. The sync writes it too (pve.SubnetDetail), but a site may run without one.
			"subnetDetails": []any{map[string]any{"cidr": result.CIDR, "gateway": result.Gateway, "snat": snat, "staticPool": !zoneDHCP}},
		}),
		CreatedAt: &now, UpdatedAt: &now,
		Info: &cloud.Info{CreatedAt: &now, UpdatedAt: &now},
	}
	saved, err := h.cloud.Insert(ctx, cr)
	if err != nil {
		saved = cr
	}
	release()
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_CREATE", "", saved)
	httpx.OK(w, *saved)
}

// liveClusterOn names a cluster that still exists and holds addresses among rows.
func liveClusterOn(rows []PublicIP, clusters []cloud.CloudResource) string {
	for _, row := range rows {
		if row.NIC != ReservedNIC {
			continue
		}
		for i := range clusters {
			if kamajiReservation(clusters[i].ExternalID) == row.ServerID {
				return clusters[i].ExternalID
			}
		}
	}
	return ""
}

// pveDeleteNetwork removes a vnet (guarded: no pool VM NIC and no live cluster may sit on it).
func (h *Handler) pveDeleteNetwork(ctx context.Context, w http.ResponseWriter, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource) bool {
	client := ctx
	ctx = context.WithoutCancel(ctx) // see pveCreate
	ps, err := h.pveFor(es)
	if err != nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "proxmox client not ready")
		return false
	}
	netCfg := es.PVENetworkConfig()
	return h.withSDNLock(ctx, client, w, ps, func(ctx context.Context) error {
		// The change before this one may have deleted the network, or added a subnet whose range has to go too. Every check
		// is made here: a cluster may have taken addresses on the network while this waited.
		now, err := h.cloud.FindByID(ctx, cr.ID)
		if err != nil {
			return err
		}
		if !resourceOwnedBy(now, proj.ID) || now.ServiceID != es.ID || now.Type != cloud.TypeNetwork || now.ExternalID != cr.ExternalID {
			return httpx.NotFound("Resource not found")
		}
		*cr = *now
		if err := h.checkPeeredNetwork(ctx, es.ID, cr.ID); err != nil {
			return err
		}
		if err := h.vpnGuardNetwork(ctx, proj, es.ID, cr.ID); err != nil {
			return err
		}
		if h.publicIPs != nil {
			rows, err := h.publicIPs.InNetwork(ctx, es.ID, cr.ExternalID)
			if err != nil {
				return err
			}
			clusters, err := h.cloud.FindByProjectAndType(ctx, proj.ID, cloud.TypeKubernetesCluster)
			if err != nil {
				return err
			}
			if id := liveClusterOn(rows, clusters); id != "" {
				return httpx.NewError(http.StatusConflict, http.StatusConflict, "Network is in use by cluster "+id)
			}
		}
		if held, err := h.cloud.ClusterNetworkHeld(ctx, proj.ID, es.ID, cr.ExternalID); err != nil {
			return err
		} else if held {
			return httpx.NewError(409, 409, "Network is held by a registered Kubernetes cluster")
		}
		if err := h.checkMetalVNet(ctx, es.ID, cr.ExternalID); err != nil {
			return err
		}
		if err := h.checkMigrationNetwork(ctx, es.ID, cr.ExternalID); err != nil {
			return err
		}
		if err := h.checkRunnerNetwork(ctx, es.ID, cr.ExternalID); err != nil {
			return err
		}
		// A handover that just released its hold is visible in the project pool.
		inUse, err := ps.VnetInUse(ctx, proj.ID, cr.ExternalID)
		if err != nil {
			return pveVolumeErr(err)
		}
		if inUse {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "Network is in use by a server")
		}
		if err := h.pveServersSeen(ctx, ps, es.ID, proj.ID); err != nil {
			return pveVolumeErr(err)
		}
		// A freed CIDR may be carved for another tenant next, so no export may still list it.
		cidrs := networkCIDRs(cr)
		return h.withShareAccessRevoked(ctx, proj.ID, cidrs, func() error {
			row := *cr // cr keeps them, for the history below
			if err := h.revokeNetworkCIDRs(ctx, &row, cidrs); err != nil {
				return err
			}
			if err := ps.DeleteNetwork(ctx, proj.ID, cr.ExternalID); err != nil {
				return err
			}
			// Shrink the project's allow-list (a freed CIDR may be carved for another
			// tenant next). No pool = nothing was ever isolated.
			if netCfg.CIDRPool != "" {
				if err := ps.ReconcileIsolation(ctx, proj.ID, netCfg.CIDRPool, netCfg.BlockedCIDRs, netCfg.SandboxCIDRs, es.PVESandboxEndpoints()...); err != nil {
					return fmt.Errorf("isolation: %w", err)
				}
			}
			// Lab-verified (PVE 9.2): a zone and its last vnet can go in one apply.
			if netCfg.Isolation == pve.IsolationEVPN {
				if _, err := ps.DeleteProjectZoneIfEmpty(ctx, proj.ID); err != nil {
					return err
				}
			}
			if err := ps.ApplyAndWait(ctx); err != nil {
				return err
			}
			// Addresses of a cluster already deleted: its VMs are gone (VnetInUse) and the vnet goes with them.
			if h.publicIPs != nil {
				if err := h.publicIPs.purgeClusterRows(ctx, es.ID, cr.ExternalID); err != nil {
					return err
				}
			}
			// Under the lock: a refresh right after must not read the deleted network's CIDR off its row.
			return h.cloud.DeleteAndArchive(ctx, cr, time.Now().UTC())
		})
	})
}

// pveTeardownNetworks removes what a torn-down project leaves on the SDN and the
// cluster firewall once its VMs are gone: its vnets (+ isolation rules), its EVPN
// zone (evpn-per-project; a no-op in shared mode) and its security groups.
// Idempotent, so a failed teardown can simply be re-run. One lock and one apply for all of it.
func (h *Handler) pveTeardownNetworks(ctx context.Context, ps *pve.Service, serviceID, projectID string) error {
	ctx, unlock, err := h.lockSDN(context.WithoutCancel(ctx), ctx, SDNJobWait) // see pveCreate
	if err != nil {
		return err
	}
	defer unlock()
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, serviceID, projectID, cloud.TypeNetwork)
	if err != nil {
		return err
	}
	if err := ps.RestoreNetworkOwners(ctx, projectID, rows); err != nil {
		return err
	}
	if err := h.endProjectPeerings(ctx, serviceID, projectID); err != nil {
		return err
	}
	staged, err := ps.TeardownProjectNetworks(ctx, projectID)
	if err != nil {
		return err
	}
	gone, err := ps.DeleteProjectZoneIfEmpty(ctx, projectID)
	if err != nil {
		return err
	}
	if staged || gone {
		if err := ps.ApplyAndWait(ctx); err != nil {
			return err
		}
	}
	return ps.DeleteProjectSecurityGroups(ctx, projectID)
}

// pvePickCIDR returns the network's CIDR: the requested one (canonicalized)
// when it sits inside the provider's cidrPool and overlaps nothing in used, or
// — when requested is blank — the first free /24 of the pool. used is every
// subnet on the cluster (all projects): non-overlap is what the shared-zone
// isolation rules rely on.
func pvePickCIDR(requested, pool string, used []string) (string, *httpx.HTTPError) {
	if pool == "" {
		return "", httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "No network CIDR pool is configured on this provider")
	}
	_, poolNet, err := net.ParseCIDR(pool)
	if err != nil {
		return "", httpx.BadRequest("provider cidrPool is invalid")
	}
	ones, bits := poolNet.Mask.Size()
	if bits != 32 || ones > 24 {
		return "", httpx.BadRequest("cidrPool must be an IPv4 range of /24 or larger")
	}
	var usedNets []*net.IPNet
	for _, u := range used {
		if _, n, err := net.ParseCIDR(u); err == nil {
			usedNets = append(usedNets, n)
		}
	}
	overlaps := func(n *net.IPNet) bool {
		for _, u := range usedNets {
			if u.Contains(n.IP) || n.Contains(u.IP) {
				return true
			}
		}
		return false
	}
	if requested != "" {
		_, want, err := net.ParseCIDR(requested)
		if err != nil {
			return "", httpx.BadRequest("Invalid CIDR")
		}
		wantOnes, _ := want.Mask.Size()
		if !poolNet.Contains(want.IP) || wantOnes < ones {
			return "", httpx.BadRequest("CIDR must be inside the provider's network pool " + poolNet.String())
		}
		if wantOnes > 29 {
			return "", httpx.BadRequest("CIDR must be /29 or larger")
		}
		if overlaps(want) {
			return "", httpx.NewError(http.StatusConflict, http.StatusConflict, "CIDR overlaps an existing network")
		}
		return want.String(), nil
	}
	base := poolNet.IP.To4()
	n := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	count := 1 << (24 - ones) // /24s in the pool
	for i := 0; i < count; i++ {
		c := n + uint32(i)<<8
		cand := &net.IPNet{IP: net.IPv4(byte(c>>24), byte(c>>16), byte(c>>8), 0).To4(), Mask: net.CIDRMask(24, 32)}
		if !overlaps(cand) {
			return cand.String(), nil
		}
	}
	return "", httpx.NewError(http.StatusConflict, http.StatusConflict, "The provider's network CIDR pool is exhausted")
}

// pveDetachPublicNIC unplugs a VM's public NIC and frees its address. Empty net1's ipfilter first: the NIC cannot use
// the address any more once it is reallocated. The address goes back to the pool only after the NIC is gone. The NIC
// goes in a write of its own: a guest that still boots does not release it, and then the server is as it was
// (SetLiveConfig), with its address and its filter.
// Lab-verified (PVE 9.2): an empty ipfilter-net1 set drops all net1 egress, and deleting an absent
// net1/ipconfig1 key only warns.
// The caller holds the server (admitRebuild), and ctx ends with that hold and not with the client: from then on another
// action may give the server a public NIC again, so nothing below may outlive ctx.
// only is the allocation to give back, which the caller knows to be this VM's. nil: each public one that is (pveHasAddress).
func (h *Handler) pveDetachPublicNIC(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, vm *pve.ClusterResource, serverID string, only *PublicIP) error {
	// net0 takes the default route back (see the attach below), except on a gateway server.
	restore := map[string]string{}
	held, err := h.publicIPs.ForServer(ctx, es.ID, serverID)
	if err != nil {
		return err
	}
	var back []PublicIP // the public NIC's
	if only != nil {
		back = append(back, *only)
	}
	for _, row := range held {
		if row.ProjectID != proj.ID || row.NIC != privateNIC && (row.NIC != publicNIC || only != nil) {
			continue
		}
		if ours, err := h.pveHasAddress(ctx, ps, vm, row, only == nil); err != nil {
			return err
		} else if !ours {
			continue
		}
		if row.NIC == publicNIC {
			back = append(back, row)
		}
		if row.NIC == privateNIC {
			address := fmt.Sprintf("ip=%s/%d", row.IP, row.Prefix)
			if !pve.HasTag(vm.Tags, pve.TagGateway) {
				_, gateway, _, _, _, gerr := ps.VnetStaticPoolFor(ctx, row.NetworkID, row.IP)
				if gerr != nil {
					return gerr
				}
				address += ",gw=" + gateway
			}
			restore["ipconfig0"] = address
		}
	}
	if err := ps.SetIPFilter(ctx, vm.Node, vm.VMID, "net1", nil); err != nil {
		return err
	}
	if err := ps.SetLiveConfig(ctx, vm.Node, vm.VMID, nil, "net1"); err != nil {
		if len(back) > 0 {
			if ferr := ps.SetIPFilter(ctx, vm.Node, vm.VMID, "net1", []string{back[0].IP + "/32"}); ferr != nil {
				slog.Error("public network: a server that keeps its card has no address filter entry, detach again", "project", proj.ID, "server", serverID, "err", ferr)
			}
		}
		return err
	}
	giveBack := func() error {
		up, err := ps.C.SetVMConfig(ctx, vm.Node, vm.VMID, restore, "ipconfig1")
		if err != nil {
			return err
		}
		return ps.C.WaitTask(ctx, up)
	}
	if err := giveBack(); err != nil {
		slog.Warn("public network: the default route of a detached server, trying once more", "project", proj.ID, "server", serverID, "err", err)
		if err := giveBack(); err != nil {
			return err
		}
	}
	if err := h.dropSavedNetwork(ctx, es.ID, serverID); err != nil {
		return err
	}
	return h.publicIPs.releaseRows(ctx, back)
}

// dropSavedNetwork takes the network out of the record of an interrupted rollback, once an attach or a detach has changed it:
// the sync would write the old one back, with an address that the server may have no more (pve.StartStopped). The start
// stays on record. The caller holds the server.
func (h *Handler) dropSavedNetwork(ctx context.Context, serviceID, serverID string) error {
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, serviceID, serverID)
	if err != nil || row == nil {
		return err
	}
	rec, err := h.cloud.StartAgainOf(ctx, row)
	if err != nil || rec == nil || len(rec.Cards) == 0 {
		return err
	}
	rec.Cards, rec.SnapshotCards = nil, nil
	return h.cloud.SetStartAgain(ctx, row, rec)
}

// pveAllowedPublicNetwork finds a provider's public network, nil when it does not exist or the
// project's PublicNetworkIds allow-list leaves it out.
func pveAllowedPublicNetwork(es *externalservice.ExternalService, proj *Project, netID string) *externalservice.PVEPublicNetwork {
	for _, n := range es.PVENetworkConfig().PublicNetworks {
		if n.ID == netID && publicNetworkAllowed(proj, es.ID, netID) {
			return &n
		}
	}
	return nil
}

// pveHasAddress says whether allocation a, which is under the number of vm, is this VM's and not that of an earlier VM of the
// number. What the VM has on that NIC decides. Where that says nothing, as after an attach that was cut off, the SERVER row
// does, if it is this VM's: until the next sync it can still be the one of the earlier VM.
func (h *Handler) pveHasAddress(ctx context.Context, ps *pve.Service, vm *pve.ClusterResource, a PublicIP, detachAll bool) (bool, error) {
	cfg, err := ps.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return false, err
	}
	nic, has := cfg.Str(a.NIC), cfg.Str("ipconfig"+strings.TrimPrefix(a.NIC, "net"))
	if strings.HasPrefix(has, "ip="+a.IP+"/") && (nic == "" || slices.Contains(strings.Split(nic, ","), "bridge="+a.NetworkID)) {
		return true, nil
	}
	// An earlier rollback may have restored another static address. When removing the whole
	// public card, also release allocations tied to this exact server, never on a single IP delete.
	if nic != "" && strings.HasPrefix(has, "ip=") && !strings.HasPrefix(has, "ip=dhcp") {
		if !detachAll || !a.IsPublic() || a.RowID == "" {
			return false, nil
		}
	}
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, a.ServiceID, a.ServerID)
	if err != nil || row == nil || row.Type != cloud.TypeServer || row.ProjectID != a.ProjectID || strAny(row.Data["pveUUID"]) == "" {
		return false, err
	}
	if _, err := ps.VMConfigOf(ctx, vm.Node, vm.VMID, strAny(row.Data["pveUUID"])); err != nil {
		if errors.Is(err, pve.ErrOtherVM) {
			err = nil
		}
		return false, err
	}
	if a.RowID != "" {
		return a.RowID == row.ID, nil
	}
	// An older allocation names no server. A server that is younger than its address got a used number.
	younger := row.CreatedAt != nil && a.CreatedAt != nil && row.CreatedAt.After(*a.CreatedAt)
	return !younger || a.BeforeRow || !a.IsPublic(), nil
}

// publicNICPlugged: the VM's public NIC is on bridge netID with address ip.
func publicNICPlugged(cfg pve.VMConfig, netID, ip string) bool {
	nic, ipcfg := cfg.Str(publicNIC), cfg.Str("ipconfig1")
	return slices.Contains(strings.Split(nic, ","), "bridge="+netID) && strings.HasPrefix(ipcfg, "ip="+ip+"/")
}

// pvePublicNetworkAction handles ATTACH_PUBLIC_NETWORK / DETACH_PUBLIC_NETWORK on
// a SERVER: inbound reachability = a second NIC (net1) on an admin-designated
// bridge with one address from that network's pool (no floating IPs in the PVE
// model). Returns handled.
func (h *Handler) pvePublicNetworkAction(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, cr *cloud.CloudResource, action string, data map[string]any) bool {
	if action != "ATTACH_PUBLIC_NETWORK" && action != "DETACH_PUBLIC_NETWORK" {
		return false
	}
	ctx := r.Context()
	ps, err := h.pveFor(es)
	if err != nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "proxmox client not ready")
		return true
	}
	if action == "ATTACH_PUBLIC_NETWORK" {
		netID := strAny(data["networkId"])
		ip, seeded, err := h.pvePlugPublic(ctx, ps, es, proj, cr, netID, false)
		if err != nil {
			h.fail(w, err)
			return true
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", action, cr)
		httpx.OK(w, map[string]any{"result": map[string]any{"ip": ip.IP, "networkId": netID, "rebootRequired": seeded}})
		return true
	}
	if h.publicIPs == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "public IP service not configured")
		return true
	}
	vm, verr := ps.ResolveVM(ctx, proj.ID, cr.ExternalID)
	if verr != nil || vm == nil {
		h.fail(w, serverLookupErr(verr))
		return true
	}
	if vm.Status == "paused" { // a hot-unplug waits on the guest, which cannot answer
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "This server is suspended. Stop it first to detach its public network"))
		return true
	}
	if derr := h.pveDetachPublicNIC(ctx, ps, es, proj, vm, cr.ExternalID, nil); derr != nil {
		h.fail(w, pveVolumeErr(derr))
		return true
	}
	seeded := pve.MediaServerID(vm.Tags) == ""
	if seeded {
		h.pveReseed(ctx, ps, es, proj.ID, cr.ExternalID, vm.Node)
	}
	h.pveRefreshServerRow(ctx, ps, proj, cr)
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", action, cr)
	httpx.OK(w, map[string]any{"result": map[string]any{"rebootRequired": seeded}})
	return true
}

// appAttachPublic returns the allocation, including the id and creation time the role keeps for release.
func (h *Handler) appAttachPublic(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, row *cloud.CloudResource, role appRole, networkID string) (*PublicIP, error) {
	if !role.matchesServer(row, proj.ID, es.ID) {
		return nil, pve.ErrOtherVM
	}
	ctx, release, err := h.admitRebuildWait(ctx, 0, proj.ID, es.ID, role.ServerID)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx = pve.WithServerIdentity(h.bindServer(ctx, proj, role.ServerID), role.UUID)
	ip, _, err := h.pveAttachPublic(ctx, ps, es, proj, row, networkID)
	if err != nil {
		return nil, err
	}
	return ip, h.lbAddressRows(ctx, es, proj, role.ServerID)
}

// pveAttachPublic resumes an interrupted attach. A plugged address is enough
// only once the guest's seed also reflects the NIC.
func (h *Handler) pveAttachPublic(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource, networkID string) (*PublicIP, bool, error) {
	return h.pvePlugPublic(ctx, ps, es, proj, cr, networkID, true)
}

func (h *Handler) pvePlugPublic(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource, netID string, resume bool) (*PublicIP, bool, error) {
	if h.publicIPs == nil {
		return nil, false, httpx.NewError(503, 503, "public IP service not configured")
	}
	vm, err := ps.ResolveVM(ctx, proj.ID, cr.ExternalID)
	if err != nil || vm == nil {
		if errors.Is(err, pve.ErrOtherVM) {
			return nil, false, err
		}
		return nil, false, serverLookupErr(err)
	}
	if resume && vm.Lock != "" {
		return nil, false, pve.ErrAppGuestLocked
	}
	if pve.HasTag(vm.Tags, pve.TagMoved) {
		return nil, false, httpx.NewError(409, 409, "An imported server has no cloud-init drive for a public network. Use a load balancer instead")
	}
	pn := pveAllowedPublicNetwork(es, proj, netID)
	if pn == nil {
		return nil, false, httpx.BadRequest("Public network is not available")
	}
	// Never the management bridge (the config may have changed since test-connection).
	mgmt, err := ps.C.ManagementBridges(ctx, vm.Node)
	if err != nil {
		return nil, false, upstreamErr(computeBackend, err)
	}
	if _, bad := mgmt[netID]; bad {
		return nil, false, httpx.NewError(503, 503, fmt.Sprintf("Public network %s is the Proxmox management bridge and cannot be attached", netID))
	}
	held, err := h.publicIPs.ForServer(ctx, es.ID, cr.ExternalID)
	if err != nil {
		return nil, false, err
	}
	var ip, net0IP *PublicIP
	for i := range held {
		// PVE reuses vmids: a row a failed release left behind for another
		// project's deleted VM is never handed to this one, nor one made for another server of this project.
		if held[i].ProjectID != proj.ID || held[i].RowID != "" && held[i].RowID != cr.ID {
			continue
		}
		if resume && held[i].RowID == "" && (held[i].NIC == publicNIC || held[i].NIC == privateNIC) {
			// App allocations name their server row. A legacy allocation under
			// the same number could belong to an earlier VM of this project.
			return nil, false, pve.ErrOtherVM
		}
		switch held[i].NIC {
		case publicNIC:
			ip = &held[i]
		case "net0":
			net0IP = &held[i]
		}
	}
	// Allocation and firewall writes can take time. Check the bound VM again on
	// the same node before changing it, in particular just before plugging net1.
	still := func() error {
		now, err := ps.ResolveVM(ctx, proj.ID, cr.ExternalID)
		if err != nil {
			return err
		}
		if now == nil || now.Node != vm.Node {
			return serverLookupErr(nil)
		}
		return nil
	}
	finish := func(changed bool) (*PublicIP, bool, error) {
		seeded := pve.MediaServerID(vm.Tags) == ""
		if seeded && resume {
			if err := still(); err != nil {
				return nil, false, err
			}
			reseeded, err := h.pveSyncNetworkSeed(ctx, ps, es, proj.ID, cr.ExternalID, vm.Node, strAny(cr.Data["pveUUID"]))
			if err != nil {
				return nil, false, err
			}
			changed = changed || reseeded
		} else if seeded {
			// The customer's action is complete once the NIC is plugged.
			h.pveReseed(ctx, ps, es, proj.ID, cr.ExternalID, vm.Node)
		}
		if changed {
			h.pveRefreshServerRow(ctx, ps, proj, cr)
		}
		return ip, seeded && changed, nil
	}
	fresh := ip == nil
	if !fresh {
		if ip.NetworkID != netID {
			return nil, false, httpx.NewError(409, 409, "Server already has a public network — detach it first")
		}
		// Rewriting a plugged net1 gives it a new MAC, and the guest drops the address until a reboot.
		cfg, err := ps.C.GetVMConfig(ctx, vm.Node, vm.VMID)
		if err != nil {
			return nil, false, pveVolumeErr(err)
		}
		if publicNICPlugged(cfg, netID, ip.IP) {
			if resume {
				return finish(false)
			}
			return nil, false, httpx.NewError(409, 409, "The server is already attached to this public network, with address "+ip.IP)
		}
		// An app has its allocation on record with its date (appClaimAddress), which also keeps a late mark off it (appHolds).
		if !resume {
			if err := h.publicIPs.resume(ctx, ip); err != nil {
				return nil, false, err
			}
		}
	}
	nic, err := ps.NewNIC(ctx, proj.ID, vm.Node, vm.VMID, pve.MediaNIC(vm.Tags)+",bridge="+netID+",firewall=1")
	if err != nil {
		return nil, false, pveVolumeErr(err)
	}
	if fresh {
		if ip, err = h.pveTakePublicIP(allocateFor(ctx, cr.ID), proj, es, cr.ExternalID, pn, h.publicIPs.Allocate); err != nil {
			return nil, false, err
		}
	}
	// Anti-spoof first (VMs made before the firewall default get it here), then
	// pin net1 to its /32, then plug the NIC: it never comes up unfiltered.
	// Lab-verified (PVE 9.2): the NIC hot-plugs, but ipconfig1 reaches the guest only when
	// cloud-init re-runs (next boot), hence rebootRequired. With a gateway on both NICs the guest
	// keeps net0's default route, and replies from the public address then leave through the
	// overlay, where its ipfilter and the exit node's SNAT do not cover them. So the public NIC
	// takes the default route and a static net0 gives up its gateway. A DHCP net0 cannot.
	ipcfg := "ip=" + ip.IP + "/" + strconv.Itoa(ip.Prefix)
	if pn.Gateway != "" {
		ipcfg += ",gw=" + pn.Gateway
	}
	cfgParams := map[string]string{
		"net1":      nic,
		"ipconfig1": ipcfg,
	}
	if net0IP != nil && pn.Gateway != "" {
		cfgParams["ipconfig0"] = "ip=" + net0IP.IP + "/" + strconv.Itoa(net0IP.Prefix)
	}
	// An app's server got both when it was made, and its net0 stays pinned: a set that is lost halfway through a rebuild
	// would keep a VPN from ever passing the check of its firewall again.
	pinned := resume && net0IP != nil
	if err = still(); err == nil && pinned {
		err = ps.PinAppNIC(ctx, vm.Node, vm.VMID, net0IP.NetworkID, net0IP.IP, still)
	} else if err == nil {
		err = ps.SecureVM(ctx, vm.Node, vm.VMID)
	}
	pin := func(nic, ip string) error {
		if resume {
			if err := still(); err != nil {
				return err
			}
		}
		return ps.SetIPFilter(ctx, vm.Node, vm.VMID, nic, []string{ip + "/32"})
	}
	// SecureVM widened net0 to its subnet. Pin ordinary servers to their address; a gateway server keeps its network.
	if err == nil && !pinned && net0IP != nil && !pve.HasTag(vm.Tags, pve.TagGateway) {
		err = pin("net0", net0IP.IP)
	}
	if err == nil {
		err = pin(publicNIC, ip.IP)
	}
	if err == nil {
		err = still()
	}
	if err != nil {
		if fresh { // Only our new allocation, and only before the first attempt to plug the NIC.
			_ = h.publicIPs.release(ctx, pgdoc.M{"_id": ip.ID, "createdAt": *ip.CreatedAt, "projectId": proj.ID, "serverId": cr.ExternalID})
		}
		if errors.Is(err, pve.ErrOtherVM) {
			return nil, false, err
		}
		return nil, false, pveVolumeErr(err)
	}
	if err := ps.SetLiveConfig(ctx, vm.Node, vm.VMID, cfgParams); err != nil {
		// A NIC that the guest did not take is out of the config again, but the write of the addresses may have landed: the
		// detach gives net0 its gateway back and frees the address once no NIC is there. Anything else may still land, and
		// the address stays held until a detach.
		if fresh && errors.Is(err, pve.ErrTakenBack) {
			if err := h.pveDetachPublicNIC(ctx, ps, es, proj, vm, cr.ExternalID, ip); err != nil {
				slog.Error("public network: a refused attach keeps its address, detach it", "project", proj.ID, "server", cr.ExternalID, "ip", ip.IP, "err", err)
			}
		}
		return nil, false, pveVolumeErr(err)
	}
	if err := h.dropSavedNetwork(ctx, es.ID, cr.ExternalID); err != nil {
		return nil, false, err
	}
	return finish(true)
}

// pveSubnetAction handles ADD_SUBNET / REMOVE_SUBNET / SET_SNAT on a NETWORK: a vnet holds several
// subnets. Routing between them, and between the project's networks, needs nothing of a tenant: the
// zone's VRF is the router, and the project's isolation ACCEPT covers all its subnets.
// pveNetworkServers answers GET_SERVERS on a NETWORK: the project's SERVER rows whose VM has a NIC on the vnet. The
// VMs' configs say that, as for the delete guard: a row holds a server's addresses, not the network of each NIC.
func (h *Handler) pveNetworkServers(w http.ResponseWriter, r *http.Request, proj *Project, es *externalservice.ExternalService, cr *cloud.CloudResource, action string) bool {
	if cr.Type != cloud.TypeNetwork || action != "GET_SERVERS" {
		return false
	}
	ctx := r.Context()
	ps, ok := h.pveService(w, es)
	if !ok {
		return true
	}
	ids, err := ps.VnetVMs(ctx, proj.ID, cr.ExternalID)
	if err != nil {
		h.fail(w, pveVolumeErr(err))
		return true
	}
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeServer)
	if err != nil {
		h.fail(w, err)
		return true
	}
	rows = slices.DeleteFunc(rows, func(row cloud.CloudResource) bool { return !slices.Contains(ids, row.ExternalID) })
	httpx.OK(w, map[string]any{"result": rows})
	return true
}

func (h *Handler) pveSubnetAction(client context.Context, w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, cr *cloud.CloudResource, action string, data map[string]any) bool {
	if cr.Type != cloud.TypeNetwork || (action != "ADD_SUBNET" && action != "REMOVE_SUBNET" && action != "SET_SNAT") {
		return false
	}
	if pve.IsCustomerGatewayVNet(cr.ExternalID) {
		httpx.Err(w, http.StatusConflict, http.StatusConflict, "This network has its own gateway server. It keeps one subnet and cannot use platform SNAT")
		return true
	}
	ctx := context.WithoutCancel(r.Context()) // see pveCreate
	ps, ok := h.pveService(w, es)
	if !ok {
		return true
	}
	netCfg := es.PVENetworkConfig()
	cidr := strAny(data["cidr"])
	// The network's zone decides what a subnet can have (pveNetFlags). A project's EVPN zone is not among the provider's
	// zones: kind "", so SNAT as before.
	net, _ := cr.Data["network"].(map[string]any)
	_, snat, herr := pveNetFlags(netCfg.Zones[strAny(net["zone"])].Kind, false, map[string]any{"snat": data["snat"]})
	if herr != nil && action != "REMOVE_SUBNET" {
		h.fail(w, herr)
		return true
	}
	refresh := func(ctx context.Context) {
		if err := h.pveRefreshSubnetRow(ctx, ps, cr); err != nil {
			slog.Error("pve network: refresh subnets", "network", cr.ExternalID, "err", err)
		}
	}
	added := ""
	if !h.withSDNLock(ctx, client, w, ps, func(ctx context.Context) error {
		// As pveDeleteNetwork: the change before this one may have deleted the network.
		now, err := h.cloud.FindByID(ctx, cr.ID)
		if err != nil {
			return err
		}
		if !resourceOwnedBy(now, proj.ID) || now.ServiceID != es.ID || now.Type != cloud.TypeNetwork || now.ExternalID != cr.ExternalID {
			return httpx.NotFound("Resource not found")
		}
		*cr = *now
		if action != "SET_SNAT" {
			if err := h.checkPeeredNetwork(ctx, es.ID, cr.ID); err != nil {
				return err
			}
		} else { // to what the subnet has: no network reload for nothing
			if unchanged, err := ps.SubnetSNATIs(ctx, proj.ID, cr.ExternalID, cidr, snat); err != nil || unchanged {
				return err
			}
		}
		if err := h.checkMetalVNet(ctx, es.ID, cr.ExternalID); err != nil {
			return err
		}
		switch action {
		case "ADD_SUBNET":
			if err := h.vpnGuardSubnet(ctx, ps, proj, cr); err != nil {
				return err
			}
			used, err := ps.SubnetCIDRsForCreate(ctx, proj.ID)
			if err != nil {
				return err
			}
			picked, herr := pvePickCIDR(cidr, netCfg.CIDRPool, used)
			if herr != nil {
				return herr
			}
			if _, err := ps.AddSubnet(ctx, proj.ID, cr.ExternalID, picked, snat); err != nil {
				return pveVolumeErr(err)
			}
			added = picked
		case "REMOVE_SUBNET":
			if err := h.vpnGuardNetwork(ctx, proj, es.ID, cr.ID); err != nil {
				return err
			}
			if err := h.checkRunnerNetwork(ctx, es.ID, cr.ExternalID); err != nil {
				return err
			}
			// Check under the same lock as a migration reserving its address.
			held, err := h.publicIPs.InNetwork(ctx, es.ID, cr.ExternalID)
			if err != nil {
				return err
			}
			for _, row := range held {
				if pve.SubnetHolds(cidr, row.IP) {
					return httpx.NewError(http.StatusConflict, http.StatusConflict, "Subnet "+cidr+" is in use by server "+row.ServerID)
				}
			}
			// Off the exports first, then off the row they are made from, inside the lock: a freed CIDR may be
			// carved for another tenant next.
			return h.withShareAccessRevoked(ctx, proj.ID, []string{cidr}, func() error {
				if err := h.revokeNetworkCIDRs(ctx, cr, []string{cidr}); err != nil {
					return err
				}
				if err := ps.RemoveSubnet(ctx, proj.ID, cr.ExternalID, cidr); err != nil {
					// Refused, so nothing is staged and the row is as it was. After any other failure the sync tells.
					var refused *pve.ConflictError
					if errors.As(err, &refused) {
						refresh(ctx)
					}
					return pveVolumeErr(err)
				}
				if err := ps.ReconcileIsolation(ctx, proj.ID, netCfg.CIDRPool, netCfg.BlockedCIDRs, netCfg.SandboxCIDRs, es.PVESandboxEndpoints()...); err != nil {
					return fmt.Errorf("isolation: %w", err)
				}
				if err := ps.ApplyAndWait(ctx); err != nil {
					return err
				}
				return h.pveRefreshSubnetRow(ctx, ps, cr)
			})
		case "SET_SNAT":
			if err := ps.SetSubnetSNAT(ctx, proj.ID, cr.ExternalID, cidr, snat); err != nil {
				return pveVolumeErr(err)
			}
		}
		if err := ps.ReconcileIsolation(ctx, proj.ID, netCfg.CIDRPool, netCfg.BlockedCIDRs, netCfg.SandboxCIDRs, es.PVESandboxEndpoints()...); err != nil {
			// The next network change of anybody would apply the subnet without its rules.
			if added != "" {
				if err := errors.Join(ps.RemoveSubnet(ctx, proj.ID, cr.ExternalID, added),
					ps.ReconcileIsolation(ctx, proj.ID, netCfg.CIDRPool, netCfg.BlockedCIDRs, netCfg.SandboxCIDRs, es.PVESandboxEndpoints()...)); err != nil {
					slog.Error("pve network: a refused subnet could not be taken back and waits for the next apply", "project", proj.ID, "vnet", cr.ExternalID, "subnet", added, "err", err)
				}
			}
			return fmt.Errorf("isolation: %w", err)
		}
		if err := ps.ApplyAndWait(ctx); err != nil {
			return err
		}
		refresh(ctx) // under the lock: read after it, a subnet that is being removed could go back on the row
		return nil
	}) {
		return true
	}
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", action, cr)
	httpx.OK(w, map[string]any{"result": *cr})
	return true
}

// pveRefreshSubnetRow rereads a NETWORK row's subnets off the SDN, with what its zone makes of them (pve.SubnetDetail).
// The caller holds the sdn-apply lock. A row that the sync writes meanwhile stays as the sync left it.
func (h *Handler) pveRefreshSubnetRow(ctx context.Context, ps *pve.Service, cr *cloud.CloudResource) error {
	_, err := h.changeNetworkRow(ctx, cr, func(net map[string]any) error {
		detail, err := ps.NetworkDetail(ctx, cr.ExternalID)
		maps.Copy(net, detail)
		return err
	})
	return err
}

// revokeNetworkCIDRs takes cidrs off a NETWORK row before their removal is staged. The row is what the file share
// exports are made from (shareNetworks): when the lock is lost after the staging, whoever applies it next frees the
// CIDRs, and a row that still had them would open the exports to the project that gets them. When nothing was staged in
// the end, the sync puts them back.
func (h *Handler) revokeNetworkCIDRs(ctx context.Context, cr *cloud.CloudResource, cidrs []string) error {
	saved, err := h.changeNetworkRow(ctx, cr, func(net map[string]any) error {
		dropped := func(v any) bool { return slices.Contains(cidrs, strAny(v)) }
		if dropped(net["cidr"]) {
			delete(net, "cidr")
			delete(net, "gateway")
		}
		if subs, ok := net["subnets"].([]any); ok {
			net["subnets"] = slices.DeleteFunc(slices.Clone(subs), dropped)
		}
		if rows, ok := net["subnetDetails"].([]any); ok {
			net["subnetDetails"] = slices.DeleteFunc(slices.Clone(rows), func(v any) bool {
				row, _ := v.(map[string]any)
				return dropped(row["cidr"])
			})
		}
		return nil
	})
	if err == nil && !saved {
		return errNetworkBusy
	}
	return err
}

// changeNetworkRow writes change onto data.network of the row as it is stored now. saved is false when the row was
// written meanwhile: nothing is written then. A row that is gone, or holds no network, needs no write.
func (h *Handler) changeNetworkRow(ctx context.Context, cr *cloud.CloudResource, change func(net map[string]any) error) (saved bool, err error) {
	row, err := h.cloud.FindByID(ctx, cr.ID)
	if err != nil {
		return false, err
	}
	if row == nil {
		return true, nil
	}
	net, _ := row.Data["network"].(map[string]any)
	if net == nil {
		return true, nil
	}
	next := *row
	next.Data = maps.Clone(row.Data)
	net = maps.Clone(net)
	next.Data["network"] = net
	if err := change(net); err != nil {
		return false, err
	}
	if saved, err = h.cloud.UpdateIfUnchanged(ctx, row, &next); saved {
		*cr = next
	}
	return saved, err
}
