package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/peering"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) SetPeerings(repo *peering.Repo) { h.peerings = repo }

// SetPeerTunnel wires the optional check and repair for peerings between locations.
func (h *Handler) SetPeerTunnel(check func(context.Context, string, string) error, repair func(context.Context)) {
	h.peerTunnelCheck, h.peerTunnelRepair = check, repair
}

// checkPeeredNetwork runs under the SDN lock, before altering the agreed ranges.
func (h *Handler) checkPeeredNetwork(ctx context.Context, serviceID, networkID string) error {
	if h.peerings == nil {
		return nil
	}
	rows, err := h.peerings.Live(ctx, serviceID, networkID)
	if err != nil {
		return err
	}
	if len(rows) != 0 {
		return peeringConflict("Network is connected to another network (peering " + rows[0].ID + "). End the connection first")
	}
	return nil
}

func peeringConflict(message string) *httpx.HTTPError {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, message)
}

var errPeeringUnavailable = errors.New("the Proxmox API is not responding")

// Keep the local check's explanation in the log, not request URLs or Proxmox response fields.
func peeringCause(err error) error {
	var transport net.Error
	var api *pve.APIError
	if errors.As(err, &transport) {
		return errPeeringUnavailable
	}
	if errors.As(err, &api) {
		switch api.Status {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return errPeeringUnavailable
		}
		return fmt.Errorf("Proxmox returned HTTP %d", api.Status)
	}
	return err
}

// Only an outage applies to other peerings. A refused rule can be specific to this one.
func peeringFailure(err error, reason string) error {
	if peeringCause(err) == errPeeringUnavailable {
		return errPeeringUnavailable
	}
	return errors.New(reason)
}

// peeringProviderSettings captures only what must still be true at activation, not credentials or sync samples.
type peeringProviderSettings struct {
	status, generation, pool, isolation, zone string
	zoneConfig                                pve.ZoneConfig
	peering                                   externalservice.PVEPeering
	blocked, sandbox, allowed                 []string
}

func peeringSettings(es *externalservice.ExternalService, generation string) peeringProviderSettings {
	cfg := es.PVENetworkConfig()
	return peeringProviderSettings{es.Status, generation, cfg.CIDRPool, cfg.Isolation, cfg.DefaultZone,
		cfg.Zones[cfg.DefaultZone], cfg.Peering, cfg.BlockedCIDRs, cfg.SandboxCIDRs, es.PVESandboxEndpoints()}
}

type peeringPlan struct {
	requester, accepter peering.Side
	orgs                [2]string
	providers           [2]peeringProviderSettings
}

var errPeeringPathRead = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable,
	"Could not confirm the locations' network settings. Try again in a moment")

// peeringSide is a network's side of a connection, as its row has it now.
func peeringSide(network *cloud.CloudResource) peering.Side {
	return peering.Side{ProjectID: network.ProjectID, ServiceID: network.ServiceID, NetworkID: network.ID, VNet: network.ExternalID,
		CIDRs: slices.Sorted(slices.Values(pve.NetworkCIDRs(network)))}
}

// peeringPath reads the local rows and the path they actually have. The caller holds the SDN lock through activation.
// The provided sides need only the project and network IDs; the caller compares the completed ranges with consent.
// An empty second side checks only the requester, without looking up an unconfirmed destination.
func (h *Handler) peeringPath(ctx context.Context, a, b peering.Side) (peeringPlan, error) {
	var plan peeringPlan
	if h.pveFor == nil {
		return plan, errPeeringPathRead
	}
	var sites [2]pve.PeeringSite
	sides := []*peering.Side{&a}
	if b.ProjectID != "" {
		sides = append(sides, &b)
	}
	for i, side := range sides {
		project, err := h.svc.repo.FindByID(ctx, side.ProjectID)
		if err != nil {
			return plan, errPeeringPathRead
		}
		if project == nil || project.Status != StatusEnabled {
			return plan, peeringConflict("The other project cannot be connected now")
		}
		row, err := h.cloud.FindByID(ctx, side.NetworkID)
		if err != nil {
			return plan, errPeeringPathRead
		}
		if row == nil || row.Type != cloud.TypeNetwork || row.ProjectID != project.ID || !project.HasService(row.ServiceID) || row.ExternalID == "" {
			return plan, peeringConflict("This network is no longer available")
		}
		*side = peeringSide(row)
		plan.orgs[i] = project.OrganizationID
		if i == 0 {
			// Even when a live check fails, a repeat can identify a request already on file.
			plan.requester = a
		}
	}
	if a.ServiceID == b.ServiceID && a.ProjectID == b.ProjectID {
		return plan, peeringConflict("Already connected: networks of one project at one location reach each other")
	}
	clients := map[string]*pve.Service{}
	for i, side := range sides {
		ps := clients[side.ServiceID]
		if ps == nil {
			es, err := h.esSvc.Get(ctx, side.ServiceID)
			if errors.Is(err, externalservice.ErrNotFound) {
				return plan, peeringConflict("Network peering is not enabled at this location")
			}
			if err != nil {
				return plan, errPeeringPathRead
			}
			cfg := peeringSettings(es, es.ObservationGeneration)
			if !es.IsProxmox() || (es.Status != externalservice.StatusPublic && es.Status != externalservice.StatusPrivate) || !cfg.peering.Enabled {
				return plan, peeringConflict("Network peering is not enabled at this location")
			}
			if cfg.pool == "" || cfg.zone == "" || cfg.isolation != pve.IsolationShared {
				return plan, peeringConflict("Network peering requires shared isolation, an address pool and a default zone")
			}
			ps, err = h.pveFor(es)
			if err != nil {
				return plan, errPeeringPathRead
			}
			if err := ps.CheckIsolation(ctx, cfg.pool, cfg.blocked, cfg.sandbox, cfg.allowed...); err != nil {
				if errors.Is(err, pve.ErrFirewallRead) {
					slog.WarnContext(ctx, "network peering: could not read the cluster firewall rule list", "serviceId", side.ServiceID, "err", peeringCause(err))
					return plan, errPeeringPathRead
				}
				return plan, peeringConflict("The location cannot confirm its network isolation").WithCause(peeringCause(err))
			}
			if err := ps.C.PeeringEnforced(ctx); err != nil {
				return plan, peeringConflict("The location cannot confirm that its firewall rules are enforced").WithCause(peeringCause(err))
			}
			site, err := ps.C.PeeringSite(ctx, cfg.zone)
			if err != nil {
				return plan, errPeeringPathRead
			}
			clients[side.ServiceID], plan.providers[i], sites[i] = ps, cfg, site
		} else {
			plan.providers[i], sites[i] = plan.providers[0], sites[0]
		}
		live, err := ps.C.PeerNetwork(ctx, side.ProjectID, side.VNet)
		var refused *pve.PeerRefused
		switch {
		case errors.As(err, &refused):
			return plan, peeringConflict(refused.Reason)
		case err != nil:
			return plan, errPeeringPathRead
		case live.Pending:
			return plan, peeringConflict("The network has changes waiting for an apply. Try again in a moment")
		case live.Zone != plan.providers[i].zone:
			return plan, peeringConflict("Only networks in the default zone can be connected")
		case !slices.Equal(live.CIDRs, side.CIDRs):
			return plan, peeringConflict("The network's address ranges changed. Try again in a moment")
		}
	}
	for _, x := range a.CIDRs {
		for _, y := range b.CIDRs {
			// Both lists came from PeerNetwork, which validated every prefix.
			if netip.MustParsePrefix(x).Overlaps(netip.MustParsePrefix(y)) {
				return plan, peeringConflict("The networks' address ranges overlap")
			}
		}
	}
	if len(sides) == 1 || a.ServiceID == b.ServiceID {
		if why := sites[0].OneLocation; why != "" {
			return plan, peeringConflict(why)
		}
	} else {
		pools := [2]netip.Prefix{}
		for i, side := range []peering.Side{a, b} {
			cfg := plan.providers[i]
			pool, err := netip.ParsePrefix(cfg.pool)
			if err != nil || !pool.Addr().Is4() || slices.ContainsFunc(side.CIDRs, func(c string) bool {
				n := netip.MustParsePrefix(c) // validated by PeerNetwork
				return n.Bits() < pool.Bits() || !pool.Contains(n.Addr())
			}) {
				return plan, peeringConflict("Each network's address ranges must be inside its location's pool")
			}
			pools[i] = pool
			if gw := cfg.peering.Gateway; gw == nil || gw.Draining || sites[i].Tunnel != "" || gw.Node != sites[i].Gateway {
				return plan, peeringConflict("These locations are not connected")
			}
		}
		if pools[0].Overlaps(pools[1]) {
			return plan, peeringConflict("The locations' address pools overlap")
		}
		if h.peerTunnelCheck == nil {
			return plan, peeringConflict("These locations are not connected")
		}
		if err := h.peerTunnelCheck(ctx, a.ServiceID, b.ServiceID); err != nil {
			var told *httpx.HTTPError // made for the customer; anything else is not
			if errors.As(err, &told) {
				return plan, told
			}
			return plan, peeringConflict("These locations are not connected")
		}
	}
	// Check the rules without our ACCEPT, only once both sides are authorized.
	if len(sides) == 2 {
		for serviceID, ps := range clients {
			if err := ps.CheckPeerSeparation(ctx, a.CIDRs, b.CIDRs); err != nil {
				slog.WarnContext(ctx, "network peering: could not confirm firewall separation", "serviceId", serviceID, "err", err)
				if errors.Is(err, pve.ErrFirewallRead) {
					return plan, errPeeringPathRead
				}
				return plan, peeringConflict("Cannot confirm that the firewall can end the connection. Ask your provider to check the firewall rules")
			}
		}
	}
	plan.accepter = b
	return plan, nil
}

// activatePeering compares the checked settings under the provider and project locks. No Proxmox calls belong here.
func (h *Handler) activatePeering(ctx context.Context, id string, plan peeringPlan, by string) (peering.Peering, error) {
	return h.peerings.Activate(ctx, id, plan.requester, plan.accepter, by, func(ctx context.Context) error {
		changed := peeringConflict("Settings changed at the same time. Try again")
		sides := [2]peering.Side{plan.requester, plan.accepter}
		order := [2]int{0, 1}
		if sides[0].ProjectID > sides[1].ProjectID {
			order = [2]int{1, 0}
		}
		for _, i := range order {
			p, err := h.svc.repo.findForUpdate(ctx, sides[i].ProjectID)
			if err != nil {
				return err
			}
			if p == nil || p.Status != StatusEnabled || p.OrganizationID != plan.orgs[i] || !p.HasService(sides[i].ServiceID) {
				return changed
			}
		}
		for i, side := range sides {
			var raw externalservice.ExternalService
			found, err := h.cloud.DB().C("externalService").Get(ctx, side.ServiceID, &raw)
			if err != nil {
				return err
			}
			if !found || !reflect.DeepEqual(peeringSettings(&raw, externalservice.RawPVEObservationGeneration(&raw)), plan.providers[i]) {
				return changed
			}
		}
		// The SDN lock serializes network writes. Also catch an inventory refresh that already changed a row.
		agreed, err := h.peerings.Agreed(ctx, sides[:]...)
		if err == nil && !agreed {
			return changed
		}
		return err
	})
}

// peeringLocations lists the project carrying the rule on each cluster. At one location, only the requester does.
func peeringLocations(p peering.Peering) []peering.Side {
	if p.Requester.ServiceID == p.Accepter.ServiceID {
		return []peering.Side{p.Requester}
	}
	return []peering.Side{p.Requester, p.Accepter}
}

type peeringLocation struct {
	es     *externalservice.ExternalService
	ps     *pve.Service
	err    error
	live   *pve.Client // for the live path: a snapshot while a sweep only looks
	rules  []pve.FirewallRule
	health error
}

func (h *Handler) peeringLocation(ctx context.Context, serviceID string) peeringLocation {
	es, err := h.esSvc.Get(ctx, serviceID)
	if errors.Is(err, externalservice.ErrNotFound) {
		return peeringLocation{} // only a missing provider row, not a disabled one, counts as gone
	}
	if err != nil || !es.IsProxmox() || h.pveFor == nil {
		return peeringLocation{es: es, err: errors.New("could not read the Proxmox provider")}
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return peeringLocation{es: es, err: errors.New("could not open the Proxmox connection")}
	}
	return peeringLocation{es: es, ps: ps}
}

func (l peeringLocation) reconcile(ctx context.Context, projectID string) error {
	cfg := l.es.PVENetworkConfig()
	if err := l.ps.ReconcileIsolation(ctx, projectID, cfg.CIDRPool, cfg.BlockedCIDRs, cfg.SandboxCIDRs, l.es.PVESandboxEndpoints()...); err != nil {
		return peeringFailure(err, "could not reconcile the cluster isolation rules")
	}
	return nil
}

// settlePeeringLocation reconciles even for a suspended or deleted project. It never runs an SDN apply.
func (l peeringLocation) settle(ctx context.Context, p peering.Peering, projectID string) error {
	if l.err != nil {
		return l.err
	}
	removing := p.State == peering.Removing
	if l.ps == nil {
		if removing {
			return nil
		}
		return errors.New("the Proxmox provider is gone")
	}
	a, b := p.Requester.CIDRs, p.Accepter.CIDRs
	if removing {
		if err := l.ps.MarkEnded(ctx, p.ID, a, b); err != nil {
			return peeringFailure(err, "could not write the peering cleanup marker")
		}
	} else {
		cfg := l.es.PVENetworkConfig()
		if err := l.ps.CheckIsolation(ctx, cfg.CIDRPool, cfg.BlockedCIDRs, cfg.SandboxCIDRs, l.es.PVESandboxEndpoints()...); err != nil {
			slog.WarnContext(ctx, "network peering isolation check failed", "serviceId", l.es.ID, "err", peeringCause(err))
			return peeringFailure(err, "could not confirm that the cluster enforces its isolation rules")
		}
	}
	if err := l.reconcile(ctx, projectID); err != nil {
		return err
	}
	if removing {
		if err := l.ps.CheckPeerSeparation(ctx, a, b); err != nil {
			return err
		}
	} else {
		joined, err := l.ps.Joined(ctx, a, b)
		if err != nil {
			return err
		}
		rules, err := l.ps.C.ListClusterFirewallRules(ctx)
		if err != nil || !joined || !l.ps.PeeringRulesPresent(rules, projectID, a, b) {
			return peeringFailure(err, "the cluster firewall does not connect the networks as agreed")
		}
	}
	if err := l.ps.C.PeeringEnforced(ctx); err != nil {
		slog.WarnContext(ctx, "network peering firewall check failed", "serviceId", l.es.ID, "err", peeringCause(err))
		return peeringFailure(err, "could not confirm that the cluster firewall is enforced")
	}
	return nil
}

// SettlePeering applies or withdraws the rules after a request changes state. Busy or interrupted work is retried by the sweep.
func (h *Handler) SettlePeering(ctx context.Context, id string) error {
	return h.withPeeringLock(ctx, id, SDNRequestWait, func(ctx context.Context, p peering.Peering) error {
		return h.settlePeering(ctx, p, nil)
	})
}

func (h *Handler) withPeeringLock(ctx context.Context, id string, wait time.Duration, work func(context.Context, peering.Peering) error) error {
	ctx, unlock, err := h.lockSDN(ctx, ctx, wait)
	if err != nil {
		return err
	}
	defer unlock()
	p, err := h.peerings.Get(ctx, id)
	if errors.Is(err, peering.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return work(ctx, p)
}

func (h *Handler) settlePeering(ctx context.Context, p peering.Peering, locations peeringPass) error {
	if p.State == peering.Pending || p.WithdrawnAt != nil {
		return nil
	}
	var err error
	if p.State == peering.Active {
		p, err = h.endChangedPeering(ctx, p)
		if err != nil {
			return h.peeringHealth(ctx, p.ID, peering.Unconfirmed, err)
		}
	}
	if err := locations.each(ctx, p, func(ctx context.Context, side peering.Side) error {
		return h.peeringLocation(ctx, side.ServiceID).settle(ctx, p, side.ProjectID)
	}); err != nil {
		return h.peeringHealth(ctx, p.ID, peering.Unconfirmed, err)
	}
	if p.State == peering.Removing {
		if err := h.peerings.Withdrawn(ctx, p.ID); err != nil {
			return err
		}
		return h.peeringHealth(ctx, p.ID, "", nil)
	}
	// The health first: the customer sees it from Applied on, and the tunnel may be down since the activation.
	health := h.peeringTunnelHealth(ctx, p, h.checkPeerTunnel)
	if health != nil && health != errPeeringTunnel { // the health was not saved
		return health
	}
	if err := h.peerings.Applied(ctx, p.ID); err != nil {
		return err
	}
	return health
}

var errPeeringTunnel = errors.New("could not confirm connectivity between the locations")

func (h *Handler) checkPeerTunnel(ctx context.Context, a, b string) error {
	if h.peerTunnelCheck == nil {
		return errors.New("no tunnel check")
	}
	return h.peerTunnelCheck(ctx, a, b)
}

// peeringTunnelHealth saves the health of a peering whose rules are in place. Between locations it needs the tunnel too.
func (h *Handler) peeringTunnelHealth(ctx context.Context, p peering.Peering, tunnel func(ctx context.Context, a, b string) error) error {
	problem, reason := tunnelProblem(ctx, p, tunnel)
	return h.peeringHealth(ctx, p.ID, problem, reason)
}

func tunnelProblem(ctx context.Context, p peering.Peering, tunnel func(ctx context.Context, a, b string) error) (string, error) {
	if p.Requester.ServiceID != p.Accepter.ServiceID && tunnel(ctx, p.Requester.ServiceID, p.Accepter.ServiceID) != nil {
		return peering.TunnelDown, errPeeringTunnel
	}
	return "", nil
}

// endChangedPeering leaves the row alone if either read failed. The caller holds the SDN lock.
func (h *Handler) endChangedPeering(ctx context.Context, p peering.Peering) (peering.Peering, error) {
	agreed, err := h.peerings.Agreed(ctx, p.Requester, p.Accepter)
	if err != nil {
		return p, errPeeringAgreement
	}
	if agreed {
		return p, nil
	}
	ended, err := h.peerings.End(ctx, p.ID)
	if err != nil {
		return p, errors.New("could not end a peering whose networks changed")
	}
	return ended, nil
}

// A sweep shares health snapshots and remembers outages. Only a fresh check can confirm a write.
// Immediate settlement outside a sweep uses a nil map.
type peeringPass map[string]peeringLocation

func (locations peeringPass) each(ctx context.Context, p peering.Peering, fn func(context.Context, peering.Side) error) error {
	var out error
	for _, side := range peeringLocations(p) {
		// One unreachable site must leave time to close the other.
		err := locations[side.ServiceID].err
		if err != errPeeringUnavailable {
			call, cancel := context.WithTimeout(ctx, 30*time.Second)
			err = fn(call, side)
			if locations != nil && err != nil && (err == errPeeringUnavailable || call.Err() == context.DeadlineExceeded) {
				locations[side.ServiceID] = peeringLocation{err: errPeeringUnavailable}
			}
			cancel()
		}
		if err != nil {
			out = errors.Join(out, fmt.Errorf("location %s: %w", side.ServiceID, err))
		}
	}
	return out
}

func warnPeering(ctx context.Context, id, problem string, reason error) {
	slog.WarnContext(ctx, "network peering not confirmed", "peering", id, "problem", problem, "reason", reason.Error())
}

// The supplied reason is written to operator state and logs, never a raw upstream error or customer data.
func (h *Handler) peeringHealth(ctx context.Context, id, problem string, reason error) error {
	var detail string
	if reason != nil {
		detail = reason.Error()
		warnPeering(ctx, id, problem, reason)
	}
	if err := h.peerings.SetHealth(ctx, id, problem, detail); err != nil {
		return errors.Join(reason, errors.New("could not save network peering health"))
	}
	return reason
}

// SweepPeerings expires requests, retries incomplete work, and checks or repairs connections that were installed.
func (h *Handler) SweepPeerings(ctx context.Context) {
	if h.peerings == nil {
		return
	}
	if h.peerTunnelRepair != nil {
		h.peerTunnelRepair(ctx)
	}
	rows, err := h.peerings.Open(ctx)
	if err != nil {
		slog.WarnContext(ctx, "network peering sweep could not read the peering rows")
		return
	}
	if len(rows) == 0 {
		return
	}
	now, err := h.peerings.SweepTime(ctx)
	if err != nil {
		slog.WarnContext(ctx, "network peering sweep could not read the database clock")
		return
	}
	// The job has a deadline. Don't leave the newest rows until last on every pass.
	rand.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
	locations := peeringPass{}
	// One live look at each tunnel in a pass, however many peerings use it.
	tunnels := map[[2]string]error{}
	tunnel := func(ctx context.Context, a, b string) error {
		pair := [2]string{min(a, b), max(a, b)}
		err, known := tunnels[pair]
		if !known {
			err = h.checkPeerTunnel(ctx, a, b)
			tunnels[pair] = err
		}
		return err
	}
	var nextLock <-chan time.Time
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		switch {
		case row.State == peering.Pending:
			if !now.Before(row.ExpiresAt) {
				err = h.peerings.ExpirePending(ctx, row.ID)
			}
		case row.WithdrawnAt != nil && now.Before(row.WithdrawnAt.Add(peering.FinishAfter)):
			continue
		default:
			// The lock holds up every other network change of the site, so a peering that needs nothing goes without it.
			var look *peeringLook
			if row.State == peering.Active && row.AppliedAt != nil {
				look = h.lookAtPeering(ctx, row, now, locations, tunnel)
				if !look.differs && look.problem == row.Problem && look.detail() == row.LastError {
					if err = look.reason; err != nil {
						warnPeering(ctx, row.ID, look.problem, err)
					}
					break
				}
			}
			// SDN waiters poll without a queue. Leave them a full poll between locked rows.
			if nextLock != nil {
				select {
				case <-ctx.Done():
					return
				case <-nextLock:
				}
			}
			err = h.withPeeringLock(ctx, row.ID, SDNRequestWait, func(ctx context.Context, p peering.Peering) error {
				switch {
				case p.WithdrawnAt != nil:
					if now.Before(p.WithdrawnAt.Add(peering.FinishAfter)) {
						return nil
					}
					return h.finishPeering(ctx, p, locations)
				case look != nil && !look.differs && reflect.DeepEqual(p, row): // only the health is another one
					return h.peeringHealth(ctx, p.ID, look.problem, look.reason)
				case p.State == peering.Active && p.AppliedAt != nil:
					return h.checkPeering(ctx, p, now, locations, tunnel)
				default:
					return h.settlePeering(ctx, p, locations)
				}
			})
			nextLock = time.After(2 * sdnLockPoll)
		}
		if err != nil {
			slog.WarnContext(ctx, "network peering sweep will retry", "peering", row.ID)
			err = nil
		}
	}
}

func (h *Handler) finishPeering(ctx context.Context, p peering.Peering, locations peeringPass) error {
	if err := locations.each(ctx, p, func(ctx context.Context, side peering.Side) error {
		l := h.peeringLocation(ctx, side.ServiceID)
		if l.err != nil || l.ps == nil {
			return l.err
		}
		if err := l.ps.ClearEnded(ctx, p.ID); err != nil {
			return peeringFailure(err, "could not clear the peering cleanup marker")
		}
		return nil
	}); err != nil {
		return h.peeringHealth(ctx, p.ID, peering.Unconfirmed, err)
	}
	return h.peerings.Finish(ctx, p.ID)
}

// peeringLook is what a sweep found without the SDN lock. Only when the peering differs is there something to end or repair.
type peeringLook struct {
	problem string
	reason  error
	differs bool
}

func (l *peeringLook) detail() string {
	if l.reason == nil {
		return ""
	}
	return l.reason.Error()
}

var (
	errPeeringAgreement = errors.New("could not confirm the agreed network rows")
	errPeeringDiffers   = errors.New("the live path or its cluster firewall rule differed from the peering")
)

// lookAtPeering reads a peering that was applied and changes nothing. Another change can run meanwhile, so what differs here
// is read again under the SDN lock (checkPeering).
func (h *Handler) lookAtPeering(ctx context.Context, p peering.Peering, now time.Time, locations peeringPass, tunnel func(ctx context.Context, a, b string) error) *peeringLook {
	agreed, err := h.peerings.Agreed(ctx, p.Requester, p.Accepter)
	if err != nil {
		return &peeringLook{problem: peering.Unconfirmed, reason: errPeeringAgreement}
	}
	if !agreed {
		return &peeringLook{differs: true}
	}
	if err := locations.each(ctx, p, func(ctx context.Context, side peering.Side) error {
		_, err := h.peeringSnapshot(ctx, side.ServiceID, now, locations).check(ctx, p, side)
		return err
	}); err != nil {
		return &peeringLook{problem: peering.Unconfirmed, reason: err, differs: errors.Is(err, errPeeringDiffers)}
	}
	problem, reason := tunnelProblem(ctx, p, tunnel)
	return &peeringLook{problem: problem, reason: reason}
}

// readRules also fails on a null list, which cannot confirm anything.
func (l *peeringLocation) readRules(ctx context.Context) {
	l.rules, l.err = l.ps.C.ListClusterFirewallRules(ctx)
	if l.err != nil || l.rules == nil {
		l.rules, l.err = nil, peeringFailure(l.err, "could not read the location's cluster firewall rules")
	}
}

// peeringSnapshot reads a location once in a sweep.
func (h *Handler) peeringSnapshot(ctx context.Context, serviceID string, now time.Time, locations peeringPass) peeringLocation {
	l, ok := locations[serviceID]
	if ok {
		return l
	}
	l = h.peeringLocation(ctx, serviceID)
	if l.ps != nil {
		l.live = l.ps.C.PeerSnapshot()
		l.readRules(ctx)
		sample, known := l.es.PVEFirewallEnforced()
		switch {
		case l.err != nil: // without the rules, the enforcement confirms nothing
		case !known || !sample.OK || sample.At.After(now) || now.Sub(sample.At) >= 45*time.Minute:
			l.health = l.ps.C.PeeringEnforced(ctx)
		default:
			l.health = l.ps.C.PeeringHostRulesEnforced(ctx)
		}
	}
	locations[serviceID] = l
	return l
}

// check compares a location with an applied peering. agrees: the path is the agreed one, whatever the rules are.
func (l peeringLocation) check(ctx context.Context, p peering.Peering, side peering.Side) (agrees bool, err error) {
	if l.err != nil {
		return false, l.err
	}
	if l.ps == nil {
		return false, errors.New("the Proxmox provider is gone")
	}
	cfg := l.es.PVENetworkConfig()
	end := func(s peering.Side) pve.PeerEnd {
		return pve.PeerEnd{ProjectID: s.ProjectID, VNet: s.VNet, CIDRs: s.CIDRs}
	}
	grant := pve.PeerGrant{ID: p.ID, Zone: cfg.DefaultZone, Here: []pve.PeerEnd{end(side)}}
	oneLocation := p.Requester.ServiceID == p.Accepter.ServiceID
	if oneLocation {
		grant.Here = append(grant.Here, end(p.Accepter))
	} else if cfg.Peering.Gateway != nil {
		grant.Gateway = cfg.Peering.Gateway.Node
	}
	why, err := l.live.PeerMismatch(ctx, grant)
	if err != nil {
		return false, peeringFailure(err, "could not read the live network path")
	}
	agrees = why == "" && (oneLocation || grant.Gateway != "")
	if !agrees || !l.ps.PeeringRulesPresent(l.rules, side.ProjectID, p.Requester.CIDRs, p.Accepter.CIDRs) {
		return agrees, errPeeringDiffers
	}
	if l.health != nil {
		return true, peeringFailure(l.health, "could not confirm that the cluster firewall is enforced")
	}
	return true, nil
}

// checkPeering ends or repairs a peering that differed without the lock. The caller holds the SDN lock.
func (h *Handler) checkPeering(ctx context.Context, p peering.Peering, now time.Time, locations peeringPass, tunnel func(ctx context.Context, a, b string) error) error {
	p, err := h.endChangedPeering(ctx, p)
	if err != nil {
		return h.peeringHealth(ctx, p.ID, peering.Unconfirmed, err)
	}
	if p.State == peering.Removing {
		return h.settlePeering(ctx, p, locations)
	}
	if err := locations.each(ctx, p, func(ctx context.Context, side peering.Side) error {
		l := h.peeringSnapshot(ctx, side.ServiceID, now, locations)
		if l.rules != nil { // a location that did not answer in this pass is not asked again
			health := l.health
			l = h.peeringLocation(ctx, side.ServiceID)
			l.health = health
			if l.ps != nil {
				l.live = l.ps.C
				l.readRules(ctx)
			}
			if l.rules == nil {
				locations[side.ServiceID] = l
			}
		}
		agrees, err := l.check(ctx, p, side)
		if err == errPeeringDiffers && (l.health == nil || !agrees) { // a stale grant can be removed even when enforcement is uncertain
			if err := l.reconcile(ctx, side.ProjectID); err != nil {
				return err
			}
		}
		return err
	}); err != nil {
		return h.peeringHealth(ctx, p.ID, peering.Unconfirmed, err)
	}
	return h.peeringTunnelHealth(ctx, p, tunnel)
}

// endProjectPeerings removes this location's rules before teardown frees any ranges. It confirms withdrawal here if
// this is the only location; otherwise the sweep will confirm it once both locations can be checked.
func (h *Handler) endProjectPeerings(ctx context.Context, serviceID, projectID string) error {
	if h.peerings == nil {
		return nil
	}
	rows, err := h.peerings.ForProject(ctx, projectID)
	if err != nil {
		return err
	}
	var ending []peering.Peering
	for _, p := range rows {
		if p.State == peering.Pending || p.WithdrawnAt != nil {
			continue
		}
		p, err := h.peerings.End(ctx, p.ID)
		if err != nil {
			return err
		}
		ending = append(ending, p)
	}
	for _, p := range ending {
		for _, side := range peeringLocations(p) {
			if side.ServiceID == serviceID {
				if err := h.peeringLocation(ctx, serviceID).settle(ctx, p, side.ProjectID); err != nil {
					return h.peeringHealth(ctx, p.ID, peering.Unconfirmed, fmt.Errorf("location %s: %w", serviceID, err))
				}
				if p.Requester.ServiceID == p.Accepter.ServiceID {
					if err := h.peerings.Withdrawn(ctx, p.ID); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}
