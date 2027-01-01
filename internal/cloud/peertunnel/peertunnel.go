// Package peertunnel joins two locations by the WireGuard tunnel of their gateway nodes: what the operator sets, sees
// and runs as root, and whether the two reach each other now. The rules, the fabric and the command themselves are
// package pve's. The order is always the same: the firewall rules that close a tunnel, then the command that saves it,
// then the apply that starts it. Any network apply of a customer starts a saved tunnel too.
package peertunnel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/peering"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	// readWait bounds what is read of one location: one that is off must not hold up the others.
	readWait = 10 * time.Second
	// workWait is longer than an apply may take (pve.Service.ApplyAndWait).
	workWait = 12 * time.Minute
	// repairWait has room for the wait for the SDN lock.
	repairWait = time.Minute
)

// Conflicts says which locations cannot be joined (package admin owns the check).
type Conflicts interface {
	// Between is why two locations cannot be joined, also because one could not be read. "" = they can.
	Between(a, b string) string
	// Incomplete is what could not be read of a location, "" = nothing.
	Incomplete(id string) string
}

// ConflictCheck reads all locations. It writes nothing.
type ConflictCheck func(ctx context.Context) (Conflicts, error)

// Lock takes the one lock for SDN changes (project.HoldSDN): asker ends the wait and not the work.
type Lock func(ctx, asker context.Context) (work context.Context, release func(), ok bool, err error)

// Store saves the gateway of a location, nil = none, in a transaction under externalservice.PVEProvidersLock. It calls
// unchanged in there first and saves nothing when that fails.
type Store func(ctx context.Context, gateway *externalservice.PVEPeeringGateway, unchanged func(context.Context) error) error

// Compared runs fn in a transaction under externalservice.PVEProvidersLock: no location is saved meanwhile.
type Compared func(ctx context.Context, fn func(context.Context) error) error

type Tunnels struct {
	providers *externalservice.Service
	peerings  *peering.Repo
	pveFor    func(*externalservice.ExternalService) (*pve.Service, error)
	lock      Lock
}

func New(providers *externalservice.Service, peerings *peering.Repo, pveFor func(*externalservice.ExternalService) (*pve.Service, error), lock Lock) *Tunnels {
	return &Tunnels{providers: providers, peerings: peerings, pveFor: pveFor, lock: lock}
}

func conflict(format string, args ...any) *httpx.HTTPError {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(format, args...))
}

func unread(what string, cause error) error {
	return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Could not read "+what+". Nothing was changed. Try again").WithCause(cause)
}

// site is a Proxmox location and, after read, its end of the tunnels.
type site struct {
	id, name string
	cfg      externalservice.PVENetwork
	pool     string // as the rules and the fabric write it, "" = none
	gw       *externalservice.PVEPeeringGateway
	ps       *pve.Service
	fabric   pve.PeeringFabric
	err      error // the location could not be read
	quiet    error // only the live state of the peers could not be read: the gateway node does not answer
}

func (t *Tunnels) sites(ctx context.Context) (map[string]*site, error) {
	all, err := t.providers.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return nil, err
	}
	out := map[string]*site{}
	for i := range all {
		es := &all[i]
		if !es.IsProxmox() {
			continue
		}
		s := &site{id: es.ID, name: es.Name, cfg: es.PVENetworkConfig()}
		s.gw = s.cfg.Peering.Gateway
		if p, err := netip.ParsePrefix(s.cfg.CIDRPool); err == nil {
			s.pool = p.Masked().String()
		}
		s.ps, s.err = t.pveFor(es)
		out[s.id] = s
	}
	return out, nil
}

// location is one of sites, for a request.
func (t *Tunnels) location(ctx context.Context, id string) (own *site, all map[string]*site, err error) {
	all, err = t.sites(ctx)
	if err != nil {
		return nil, nil, err
	}
	if own = all[id]; own == nil {
		return nil, nil, httpx.NotFound("Location not found")
	}
	if own.err != nil {
		return nil, nil, unread("this location: check its Proxmox connection", own.err)
	}
	return own, all, nil
}

// withGateway are the other locations that have one, in a fixed order.
func withGateway(all map[string]*site, id string) (out []*site) {
	for _, k := range slices.Sorted(maps.Keys(all)) {
		if k != id && all[k].gw != nil {
			out = append(out, all[k])
		}
	}
	return out
}

func (s *site) read(ctx context.Context) {
	if s.err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, readWait)
	defer cancel()
	f, err := s.ps.C.PeeringFabric(ctx, s.gw.Node)
	s.fabric = f
	if f.Exists {
		s.quiet = err
	} else {
		s.err = err
	}
}

// fabricRead is read for a caller that changes something: what is saved and running must be known, and ours.
func (s *site) fabricRead(ctx context.Context) error {
	if s.read(ctx); s.err != nil {
		return unread("the tunnel of this location in Proxmox", s.err)
	}
	return s.ours()
}

func (s *site) ours() error {
	if s.fabric.Foreign {
		return conflict("This location has an SDN fabric pcwan that the gateway command did not make, or that somebody changed. Remove it in Proxmox first")
	}
	return nil
}

// tunnel is the other location o as s sees it.
func (s *site) tunnel(o *site) pve.Tunnel {
	return pve.Tunnel{RemoteID: o.id, RemotePool: o.pool, RemoteAddress: o.gw.Address, Port: s.gw.Port, RemotePort: o.gw.Port}
}

// joins reports whether peers, the saved or the running ones of a location, have o as it is now.
func joins(peers map[string]pve.FabricPeer, o *site) bool {
	p, ok := peers[pve.PeerNodeName(o.id)]
	return ok && !p.NoRoute && p.Key != "" && p.Key == o.fabric.PublicKey &&
		p.Endpoint == fmt.Sprintf("%s:%d", o.gw.Address, o.gw.Port) && slices.Equal(p.AllowedIPs, []string{o.pool})
}

// gateway is the one node that can end a tunnel here, or why there is none.
func (s *site) gateway(ctx context.Context) (node, reason string, err error) {
	switch {
	case s.cfg.Isolation != pve.IsolationShared:
		return "", "A tunnel needs shared isolation, not a zone per project.", nil
	case s.pool == "":
		return "", "Set the tenant address pool (cidrPool) first.", nil
	case s.cfg.DefaultZone == "":
		return "", "Set the default network zone first.", nil
	case s.ps == nil:
		return "", "", errors.New("the Proxmox connection cannot be used")
	}
	got, err := s.ps.C.PeeringSite(ctx, s.cfg.DefaultZone)
	return got.Gateway, got.Tunnel, err
}

func (s *site) enforced(ctx context.Context) error {
	err := s.ps.C.PeeringEnforced(ctx)
	var problem *pve.NotEnforced
	if errors.As(err, &problem) { // its text can name a customer's server: the peering view has the one for operators
		return conflict("The firewall rules of this location are not in force, so a tunnel would not be closed. Repair what this page says about the firewall first")
	}
	if err != nil {
		return unread("whether this location enforces its firewall rules", err)
	}
	return nil
}

// Gateways is the node that can be the gateway, or the reason why there is none.
type Gateways struct {
	Node   string `json:"node,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// States of another location, in the order in which an operator meets them.
const (
	NotSetUp      = "not_set_up"
	Overlap       = "overlap"
	CommandNeeded = "command_needed"
	ApplyNeeded   = "apply_needed"
	Connected     = "connected"
	NoAnswer      = "no_answer"
)

// Peer is another location as seen from the one of the view. Where are the locations at which something has to be done.
type Peer struct {
	ServiceID   string     `json:"serviceId"`
	Name        string     `json:"name"`
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"`
	Where       []string   `json:"where,omitempty"`
	HandshakeAt *time.Time `json:"handshakeAt,omitempty"`
}

// View is what the operator sees of the tunnels of a location. All of it is read live.
type View struct {
	Gateways  Gateways `json:"gateways"`
	PublicKey string   `json:"publicKey"`
	// TunnelConnections are the customers' peerings with other locations whose rules are not confirmed gone.
	TunnelConnections int    `json:"tunnelConnections"`
	Peers             []Peer `json:"peers"`
}

func (t *Tunnels) View(ctx context.Context, id string, check ConflictCheck) (View, error) {
	v := View{Peers: []Peer{}}
	all, err := t.sites(ctx)
	if err != nil {
		return v, err
	}
	own := all[id]
	if own == nil {
		return v, httpx.NotFound("Location not found")
	}
	if v.TunnelConnections, err = t.connections(ctx, id); err != nil {
		return v, err
	}
	var others []*site
	if own.gw != nil {
		others = withGateway(all, id)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, readWait)
		defer cancel()
		node, reason, err := own.gateway(ctx)
		if err != nil {
			reason = "Could not read the default zone from Proxmox. Check the provider connection and permissions."
		}
		v.Gateways = Gateways{Node: node, Reason: reason}
	})
	here, there := make([]error, len(others)), make([]error, len(others)) // of the rules for the pair, at either end
	var conflicts Conflicts
	if own.gw != nil {
		wg.Go(func() {
			own.read(ctx)
			for i, o := range others {
				here[i] = own.checkRules(ctx, own.tunnel(o))
			}
		})
	}
	for i, o := range others {
		wg.Go(func() {
			o.read(ctx)
			there[i] = o.checkRules(ctx, o.tunnel(own))
		})
	}
	if len(others) > 0 {
		wg.Go(func() {
			var err error
			if conflicts, err = check(ctx); err != nil {
				slog.WarnContext(ctx, "peer tunnel: the address ranges of the locations could not be compared", "error", err)
				conflicts = nil
			}
		})
	}
	wg.Wait()
	v.PublicKey = own.fabric.PublicKey
	for i, o := range others {
		p := pairState(own, o, here[i], there[i], conflicts, time.Now())
		p.ServiceID, p.Name = o.id, o.name
		v.Peers = append(v.Peers, p)
	}
	for _, o := range all {
		if o == own || own.gw != nil && o.gw != nil {
			continue
		}
		p := Peer{ServiceID: o.id, Name: o.name, State: NotSetUp}
		for _, s := range []*site{own, o} {
			if s.gw == nil {
				p.Where = append(p.Where, s.id)
			}
		}
		v.Peers = append(v.Peers, p)
	}
	slices.SortFunc(v.Peers, func(a, b Peer) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ServiceID, b.ServiceID))
	})
	return v, nil
}

func (s *site) checkRules(ctx context.Context, tunnels ...pve.Tunnel) error {
	if s.err != nil {
		return nil // said already
	}
	ctx, cancel := context.WithTimeout(ctx, readWait)
	defer cancel()
	return s.ps.CheckTunnelRules(ctx, tunnels)
}

// pairState is the state of two locations that both have a gateway. rulesA and rulesB are what is wrong with the rules
// for the pair at either end.
func pairState(a, b *site, rulesA, rulesB error, conflicts Conflicts, now time.Time) Peer {
	unchecked := ""
	if conflicts == nil {
		unchecked = "The address ranges of the locations could not be compared."
	} else if why := conflicts.Between(a.id, b.id); why != "" {
		if conflicts.Incomplete(a.id)+conflicts.Incomplete(b.id) == "" {
			return Peer{State: Overlap, Reason: why}
		}
		unchecked = why
	}
	ends := []struct {
		s, o  *site
		rules error
	}{{a, b, rulesA}, {b, a, rulesB}}
	for _, e := range ends {
		if e.s.err != nil {
			return Peer{State: NoAnswer, Reason: fmt.Sprintf("Could not read the tunnel of %q from Proxmox. Check the provider connection and permissions.", e.s.name)}
		}
	}
	var keyless, command, apply, reasons []string
	for _, e := range ends {
		saved := joins(e.s.fabric.Peers, e.o)
		if e.s.fabric.Foreign {
			reasons = append(reasons, fmt.Sprintf("%q has an SDN fabric pcwan that is not only the gateway command's.", e.s.name))
		}
		if e.s.fabric.PublicKey == "" {
			keyless = append(keyless, e.s.id)
		}
		if !saved || e.rules != nil || e.s.fabric.Foreign || e.s.fabric.Port != e.s.gw.Port {
			command = append(command, e.s.id)
		} else if !joins(e.s.fabric.Running, e.o) {
			apply = append(apply, e.s.id)
		}
		if saved && e.rules != nil {
			reasons = append(reasons, fmt.Sprintf("The firewall rules at %q are not in place: %v.", e.s.name, e.rules))
		}
	}
	// The command of a location takes in only those that have a key: first it runs where none is.
	if command = slices.Concat(keyless, command); len(keyless) > 0 {
		command = keyless
	}
	if len(command) > 0 {
		if unchecked != "" { // the command leaves such a location out
			return Peer{State: NoAnswer, Reason: unchecked}
		}
		return Peer{State: CommandNeeded, Where: command, Reason: strings.Join(reasons, " ")}
	}
	if len(apply) > 0 {
		return Peer{State: ApplyNeeded, Where: apply, Reason: unchecked}
	}
	p := Peer{State: NoAnswer, Reason: unchecked}
	for _, e := range ends {
		n := e.s.fabric.Neighbors[e.o.fabric.PublicKey]
		if n.Alive(now) {
			p.State = Connected
		}
		if !n.Handshake.IsZero() && (p.HandshakeAt == nil || n.Handshake.After(*p.HandshakeAt)) {
			p.HandshakeAt = &n.Handshake
		}
		if e.s.quiet != nil && p.Reason == "" {
			p.Reason = fmt.Sprintf("The gateway node of %q does not say how the tunnel is.", e.s.name)
		}
	}
	return p
}

// connections counts the peerings between id and other locations that are not confirmed gone.
func (t *Tunnels) connections(ctx context.Context, id string) (int, error) {
	rows, err := t.peerings.Live(ctx, id, "")
	return len(slices.DeleteFunc(rows, func(p peering.Peering) bool { return p.Requester.ServiceID == p.Accepter.ServiceID })), err
}

// snapshot is what a check of the locations stands on: this one, and every one with a gateway, each with its connection
// and network settings. What the portal copies from the other locations and the switches of peering say nothing about it.
func (t *Tunnels) snapshot(ctx context.Context, id string) (map[string]any, error) {
	all, err := t.providers.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for i := range all {
		cfg := all[i].PVENetworkConfig()
		gw := cfg.Peering.Gateway
		if !all[i].IsProxmox() || gw == nil && all[i].ID != id {
			continue
		}
		cfg.PeerCIDRs, cfg.BlockedCIDRs, cfg.Peering = nil, nil, externalservice.PVEPeering{}
		if gw != nil {
			cfg.Peering.Gateway = &externalservice.PVEPeeringGateway{Node: gw.Node, Address: gw.Address, Port: gw.Port}
		}
		out[all[i].ID] = []any{all[i].ObservationGeneration, cfg}
	}
	return out, nil
}

// unchanged answers a check that nothing of snapshot changed since now.
func (t *Tunnels) unchanged(ctx context.Context, id string) (func(context.Context) error, error) {
	before, err := t.snapshot(ctx, id)
	return func(ctx context.Context) error {
		now, err := t.snapshot(ctx, id)
		if err == nil && !reflect.DeepEqual(before, now) {
			err = conflict("The locations changed at the same time. Try again")
		}
		return err
	}, err
}

// locked runs fn under the lock for SDN changes. Who asked may leave meanwhile: that ends the wait and not the work.
func (t *Tunnels) locked(asker context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(asker), workWait)
	defer cancel()
	work, release, ok, err := t.lock(ctx, asker)
	if err != nil {
		return unread("the lock for network changes", err)
	}
	if !ok {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "Another network change is being applied. Try again in a moment").WithRetryAfter(5)
	}
	defer release()
	return fn(work)
}

// SetGateway sets the gateway of a location (nil = none), which is never edited: another one, or none, needs the tunnel
// gone from Proxmox first. The same values again only end the draining. An empty node is the possible one.
func (t *Tunnels) SetGateway(ctx context.Context, id string, want *externalservice.PVEPeeringGateway, check ConflictCheck, store Store) error {
	unchanged, err := t.unchanged(ctx, id)
	if err != nil {
		return err
	}
	own, all, err := t.location(ctx, id)
	if err != nil {
		return err
	}
	if want != nil {
		next := externalservice.PVEPeeringGateway{Node: want.Node, Address: want.Address, Port: want.Port}
		if a, err := netip.ParseAddr(next.Address); err == nil {
			next.Address = a.String()
		}
		want = &next
		if g := own.gw; g != nil && (next.Node == "" || next.Node == g.Node) && next.Address == g.Address && next.Port == g.Port {
			next.Node = g.Node
			return store(ctx, want, unchanged)
		}
	}
	if own.gw == nil {
		if want != nil {
			if err := t.possible(ctx, own, all, want, check); err != nil {
				return err
			}
		}
		return store(ctx, want, unchanged)
	}
	free := func(ctx context.Context) error {
		n, err := t.connections(ctx, id)
		if err != nil {
			return err
		}
		if n > 0 {
			return conflict("Live peerings with other locations: %d. End the connections between locations and wait until none is left", n)
		}
		return unchanged(ctx)
	}
	return t.locked(ctx, func(ctx context.Context) error {
		if err := free(ctx); err != nil {
			return err
		}
		gone := func() error {
			f, err := own.ps.C.PeeringFabric(ctx, own.gw.Node)
			if f.Exists {
				return conflict("Remove the tunnel from the node first, then press Apply: docs/cloud-integration.md#remove-or-change-a-tunnel")
			}
			if err != nil {
				return unread("whether the tunnel is gone from Proxmox", err)
			}
			return nil
		}
		if err := gone(); err != nil {
			return err
		}
		if want != nil {
			if err := t.possible(ctx, own, all, want, check); err != nil {
				return err
			}
		}
		remotes, err := own.ps.TunnelRemotes(ctx)
		if err != nil {
			return unread("the firewall rules of the tunnel", err)
		}
		var kept error
		for _, remote := range slices.Sorted(maps.Keys(remotes)) {
			if kept = own.ps.RemoveTunnelRules(ctx, remote); kept != nil {
				break
			}
		}
		// A command from before may have run on the node meanwhile (pve.RemoveTunnelRules).
		if err := gone(); err != nil {
			if _, mendErr := own.mend(ctx, all, true); mendErr != nil {
				slog.WarnContext(ctx, "peer tunnel: the firewall rules of a location could not be restored, the next pass tries again", "location", id)
			}
			return err
		}
		if kept != nil {
			return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Could not remove all firewall rules of the tunnel. The gateway stays. Try again").WithCause(kept)
		}
		return store(ctx, want, free)
	})
}

// possible checks a new gateway and fills in its node.
func (t *Tunnels) possible(ctx context.Context, own *site, all map[string]*site, want *externalservice.PVEPeeringGateway, check ConflictCheck) error {
	node, reason, err := own.gateway(ctx)
	if err != nil {
		return unread("the default zone from Proxmox", err)
	}
	if reason != "" {
		return conflict("%s", reason)
	}
	if want.Node != "" && want.Node != node {
		return conflict("Only the node %s can be the gateway of this location", node)
	}
	want.Node = node
	// The values as the command of another location will take them.
	self := pve.Tunnel{RemoteID: own.id, RemotePool: own.pool, RemoteAddress: want.Address, Port: want.Port, RemotePort: want.Port}
	takes := func(peers ...pve.Tunnel) error {
		_, err := pve.PeeringScript(pve.PeeringSetup{Gateway: node, Port: want.Port, Peers: peers})
		return err
	}
	if err := takes(self); err != nil {
		return httpx.BadRequest(err.Error())
	}
	if err := own.enforced(ctx); err != nil {
		return err
	}
	f, err := own.ps.C.PeeringFabric(ctx, node)
	if err != nil && !f.Exists {
		return unread("the SDN fabrics from Proxmox", err)
	}
	if err := (&site{fabric: f}).ours(); err != nil {
		return err
	}
	others := withGateway(all, own.id)
	if len(others) == 0 {
		return nil
	}
	conflicts, err := check(ctx)
	if err != nil {
		return unread("the address ranges of the locations", err)
	}
	for _, o := range others {
		if why := conflicts.Between(own.id, o.id); why != "" {
			return conflict("%s", why)
		}
		other := pve.Tunnel{RemoteID: o.id, RemotePool: o.pool, RemoteAddress: o.gw.Address, Port: want.Port, RemotePort: o.gw.Port}
		if err := takes(self, other); err != nil { // a third location could not have both
			return conflict("%v", err)
		}
	}
	return nil
}

// Command is the root command for the gateway node. Complete is false while another location has no key yet, or did not
// answer: the command has to be run once more then.
type Command struct {
	Script   string `json:"script"`
	Complete bool   `json:"complete"`
}

// Command puts the firewall rules in place, reads them back and only then answers the command. It names the locations
// that have a gateway and no conflict. One with a conflict that is a peer here stays in it as Proxmox has it: leaving it
// out would take a working tunnel away, and its new settings were not compared. All of it is one piece of work under the
// lock, so no gateway goes and no network comes between the comparison and the answer. The rules are written under the
// lock of the locations too: what was compared still holds then, and a save waits for the rules.
func (t *Tunnels) Command(ctx context.Context, id string, check ConflictCheck, compared Compared) (out Command, err error) {
	unchanged, err := t.unchanged(ctx, id)
	if err != nil {
		return out, err
	}
	err = t.locked(ctx, func(ctx context.Context) error {
		out, err = t.command(ctx, id, check, func(ctx context.Context, write func(context.Context) error) error {
			ctx, cancel := context.WithTimeout(ctx, repairWait)
			defer cancel()
			return compared(ctx, func(ctx context.Context) error {
				if err := unchanged(ctx); err != nil {
					return err
				}
				return write(ctx)
			})
		})
		return err
	})
	return out, err
}

func (t *Tunnels) command(ctx context.Context, id string, check ConflictCheck, compared Compared) (Command, error) {
	own, all, err := t.location(ctx, id)
	if err != nil {
		return Command{}, err
	}
	if own.gw == nil {
		return Command{}, conflict("Set the gateway of this location first")
	}
	if err := own.enforced(ctx); err != nil {
		return Command{}, err
	}
	if err := own.fabricRead(ctx); err != nil {
		return Command{}, err
	}
	var conflicts Conflicts
	others := withGateway(all, id)
	if len(others) > 0 {
		if conflicts, err = check(ctx); err != nil {
			return Command{}, unread("the address ranges of the locations", err)
		}
	}
	var join, held []*site
	var peers, kept []pve.Tunnel
	var why string
	for _, o := range others {
		w := conflicts.Between(id, o.id)
		if w == "" {
			join, peers = append(join, o), append(peers, own.tunnel(o))
			continue
		}
		why = w
		if p, ok := own.fabric.Peers[pve.PeerNodeName(o.id)]; ok {
			k, err := own.saved(o.id, p)
			if err == nil && len(p.AllowedIPs) != 1 {
				err = errors.New("it has more than one range")
			}
			if err != nil {
				return Command{}, conflict("The saved tunnel to %q was changed by hand (%v), and it cannot be written anew now: %s", o.name, err, w)
			}
			held, kept = append(held, o), append(kept, k)
		}
	}
	if len(join) == 0 && why != "" && len(own.fabric.Peers) == 0 {
		return Command{}, conflict("%s", why)
	}
	var wg sync.WaitGroup
	for i, o := range join {
		wg.Go(func() {
			if o.read(ctx); o.err == nil && !o.fabric.Foreign {
				peers[i].RemoteKey = o.fabric.PublicKey
			}
		})
	}
	wg.Wait()
	named := slices.Concat(peers, kept)
	script, err := pve.PeeringScript(pve.PeeringSetup{Gateway: own.gw.Node, Port: own.gw.Port, Peers: named})
	if err != nil {
		return Command{}, conflict("%v", err)
	}
	// The rules are last: they are written and read back after everything that can take time or fail.
	err = compared(ctx, func(ctx context.Context) error {
		ruled, err := own.ps.TunnelRemotes(ctx)
		if err != nil {
			return unread("the firewall rules of the tunnel", err)
		}
		for _, o := range held {
			if _, err = own.settle(ctx, o.id, o, ruled[o.id], true); err != nil {
				break
			}
		}
		if err == nil {
			err = own.ps.EnsureTunnelRules(ctx, peers)
		}
		if err != nil {
			return conflict("There is no command while the firewall rules of the tunnel are not in place: %v", err).WithCause(err)
		}
		return nil
	})
	if err != nil {
		return Command{}, err
	}
	return Command{Script: script, Complete: !slices.ContainsFunc(named, func(p pve.Tunnel) bool { return p.RemoteKey == "" })}, nil
}

// Apply starts what the command saved, or ends what was removed on the node. It returns when Proxmox is done, not when
// the locations reach each other.
func (t *Tunnels) Apply(ctx context.Context, id string) error {
	return t.locked(ctx, func(ctx context.Context) error {
		own, all, err := t.location(ctx, id)
		if err != nil {
			return err
		}
		if own.gw == nil {
			return conflict("Set the gateway of this location first")
		}
		if err := own.fabricRead(ctx); err != nil {
			return err
		}
		if !own.fabric.Exists {
			return conflict("There is nothing to apply. Run the command on the gateway node first")
		}
		if len(own.fabric.Peers) > 0 { // without a peer nothing can pass, and a tunnel can always be taken away
			if err := own.enforced(ctx); err != nil {
				return err
			}
			ruled, err := own.ps.TunnelRemotes(ctx)
			if err != nil {
				return unread("the firewall rules of the tunnel", err)
			}
			for _, remote := range own.remotes(all, ruled) {
				if _, saved := own.fabric.Peers[pve.PeerNodeName(remote)]; !saved {
					continue
				}
				tunnels, err := own.standing(remote, all[remote], ruled[remote])
				for _, x := range tunnels {
					err = errors.Join(err, own.ps.CheckTunnelRules(ctx, []pve.Tunnel{x}))
				}
				if err != nil {
					return conflict("The firewall rules of the tunnel are not in place. Get the command again, which writes them: %v", err)
				}
			}
		}
		err = own.ps.ApplyAndWait(ctx)
		var refused *pve.ApplyRefused
		if errors.As(err, &refused) {
			return conflict("%v", refused)
		}
		if err != nil {
			return httpx.NewError(http.StatusBadGateway, http.StatusBadGateway, "The network apply of Proxmox failed: "+err.Error()).WithCause(err)
		}
		return nil
	})
}

// remotes are the locations that have tunnel rules here or are a saved or running peer. A peer that is no location of the
// portal any more goes by its name in the fabric: its rules are needed until it is gone there.
func (s *site) remotes(all map[string]*site, ruled map[string]pve.TunnelNames) []string {
	out := slices.Collect(maps.Keys(ruled))
	known := map[string]bool{}
	for _, id := range out {
		known[pve.PeerNodeName(id)] = true
	}
	ids := map[string]string{}
	for id := range all {
		ids[pve.PeerNodeName(id)] = id
	}
	for _, peers := range []map[string]pve.FabricPeer{s.fabric.Peers, s.fabric.Running} {
		for name := range peers {
			if !known[name] {
				out, known[name] = append(out, cmp.Or(ids[name], name)), true
			}
		}
	}
	slices.Sort(out)
	return out
}

// saved is a peer of the fabric as a tunnel, with its first range.
func (s *site) saved(remote string, p pve.FabricPeer) (pve.Tunnel, error) {
	at, err := netip.ParseAddrPort(p.Endpoint)
	if err != nil || len(p.AllowedIPs) == 0 {
		return pve.Tunnel{}, fmt.Errorf("the peer %s of the tunnel has no usable endpoint or range", pve.PeerNodeName(remote))
	}
	return pve.Tunnel{RemoteID: remote, RemotePool: p.AllowedIPs[0], RemoteAddress: at.Addr().String(), Port: s.gw.Port,
		RemotePort: int(at.Port()), RemoteKey: p.Key}, nil
}

// standing are the tunnels whose rules belong here for one of remotes: one for each range that a saved or running peer
// of it has, and last the one for its range of now, if that was let in once (Command) or is a peer's. Its address of now
// counts only when a rule has it, which a Command wrote after the locations were compared; else the peer's own does. o is
// the location, nil when it is gone. None: its rules have no use any more.
func (s *site) standing(remote string, o *site, ruled pve.TunnelNames) ([]pve.Tunnel, error) {
	t := pve.Tunnel{RemoteID: remote, Port: s.gw.Port}
	var pools []string
	for _, peers := range []map[string]pve.FabricPeer{s.fabric.Peers, s.fabric.Running} {
		p, ok := peers[pve.PeerNodeName(remote)]
		if !ok {
			continue
		}
		have, err := s.saved(remote, p)
		if err != nil {
			return nil, err
		}
		if t.RemoteAddress == "" {
			t.RemoteAddress, t.RemotePort = have.RemoteAddress, have.RemotePort
		}
		for _, c := range p.AllowedIPs {
			if !slices.Contains(pools, c) {
				pools = append(pools, c)
			}
		}
	}
	if o != nil && o.gw != nil {
		compared := slices.Contains(ruled.Addresses, o.gw.Address)
		switch {
		case compared, t.RemoteAddress == "" && len(ruled.Addresses) == 0:
			t.RemoteAddress, t.RemotePort = o.gw.Address, o.gw.Port
		case t.RemoteAddress == "":
			t.RemoteAddress = ruled.Addresses[0]
		}
		if slices.Contains(ruled.Ranges, o.pool) || slices.Contains(pools, o.pool) || compared && len(ruled.Ranges)+len(pools) == 0 {
			pools = append(slices.DeleteFunc(pools, func(c string) bool { return c == o.pool }), o.pool)
		}
	}
	out := make([]pve.Tunnel, len(pools))
	for i, c := range pools {
		out[i] = t
		out[i].RemotePool = c
	}
	return out, nil
}

// mend brings the rules for the tunnels that are here already to what they must be, and removes those of a location that
// has no gateway and no peer here any more. It starts no new pair. Without write it only says whether there is work. Of a
// fabric that is not only ours the peers are not all known, so nothing is changed then.
func (s *site) mend(ctx context.Context, all map[string]*site, write bool) (work bool, err error) {
	if err := s.fabricRead(ctx); err != nil {
		return false, err
	}
	ruled, err := s.ps.TunnelRemotes(ctx)
	if err != nil {
		return false, err
	}
	var failed error
	for _, remote := range s.remotes(all, ruled) {
		todo, err := s.settle(ctx, remote, all[remote], ruled[remote], write)
		work, failed = work || todo, errors.Join(failed, err)
	}
	return work, failed
}

// settle is mend for one of remotes.
func (s *site) settle(ctx context.Context, remote string, o *site, ruled pve.TunnelNames, write bool) (work bool, err error) {
	tunnels, err := s.standing(remote, o, ruled)
	if err != nil {
		return false, err
	}
	if len(tunnels) == 0 {
		if s.carries(ruled.Ranges) {
			return false, nil
		}
		if write {
			err = s.ps.RemoveTunnelRules(ctx, remote)
		}
		return true, err
	}
	former := slices.ContainsFunc(ruled.Ranges, func(c string) bool {
		return !slices.ContainsFunc(tunnels, func(t pve.Tunnel) bool { return t.RemotePool == c })
	})
	for i, x := range tunnels {
		if s.ps.CheckTunnelRules(ctx, []pve.Tunnel{x}) == nil && (!former || i < len(tunnels)-1) {
			continue
		}
		if work = true; write {
			err = errors.Join(err, s.ps.EnsureTunnelRules(ctx, []pve.Tunnel{x}))
		}
	}
	return work, err
}

// carries reports whether the fabric, saved or running, has a location with one of these ranges.
func (s *site) carries(ranges []string) bool {
	return slices.ContainsFunc(s.fabric.Ranges, func(c string) bool {
		have, err := netip.ParsePrefix(c)
		return err != nil || slices.ContainsFunc(ranges, func(r string) bool {
			gone, err := netip.ParsePrefix(r)
			return err != nil || gone.Overlaps(have)
		})
	})
}

// Repair looks at the rules of every location with a gateway, also where customers' use is switched off. The lock is
// taken only where something has to be written.
func (t *Tunnels) Repair(ctx context.Context) {
	all, err := t.sites(ctx)
	if err != nil {
		slog.WarnContext(ctx, "peer tunnel: the locations could not be read")
		return
	}
	var wg sync.WaitGroup
	for id, s := range all {
		if s.gw == nil {
			continue
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, repairWait)
			defer cancel()
			work, err := s.mend(ctx, all, false)
			if work {
				err = t.locked(ctx, func(ctx context.Context) error {
					all, err := t.sites(ctx)
					if err != nil || all[id] == nil || all[id].gw == nil {
						return err
					}
					ctx, cancel := context.WithTimeout(ctx, repairWait)
					defer cancel()
					_, err = all[id].mend(ctx, all, true)
					return err
				})
			}
			if err != nil { // the cause can hold a gateway's address, and the operator's page says what is wrong
				slog.WarnContext(ctx, "peer tunnel: the firewall rules of a location could not be confirmed, the next pass tries again", "location", id)
				slog.DebugContext(ctx, "peer tunnel: repair", "location", id, "error", err)
			}
		})
	}
	wg.Wait()
}

// What a customer reads.
var (
	errNotConnected = conflict("These locations are not connected")
	errNoAnswer     = conflict("No answer between these locations now. Try again later")
)

// Check is nil only when the two locations reach each other now, and everything that closes the tunnel to others stands.
func (t *Tunnels) Check(ctx context.Context, a, b string) error {
	all, err := t.sites(ctx)
	if err != nil {
		return errNoAnswer
	}
	x, y := all[a], all[b]
	if a == b || x == nil || y == nil || x.gw == nil || y.gw == nil || x.gw.Draining || y.gw.Draining {
		return errNotConnected
	}
	ready := [2]bool{}
	var wg sync.WaitGroup
	for i, pair := range [2][2]*site{{x, y}, {y, x}} {
		wg.Go(func() {
			s, o := pair[0], pair[1]
			if s.read(ctx); s.err != nil || s.quiet != nil {
				return
			}
			ctx, cancel := context.WithTimeout(ctx, readWait)
			defer cancel()
			node, _, err := s.gateway(ctx)
			if s.err = err; err != nil {
				return
			}
			ready[i] = node == s.gw.Node && !s.fabric.Foreign && s.checkRules(ctx, s.tunnel(o)) == nil
		})
	}
	wg.Wait()
	now := time.Now()
	switch {
	case x.err != nil || y.err != nil || x.quiet != nil || y.quiet != nil:
		return errNoAnswer
	case !ready[0] || !ready[1] || !joins(x.fabric.Running, y) || !joins(y.fabric.Running, x):
		return errNotConnected
	case !x.fabric.Neighbors[y.fabric.PublicKey].Alive(now) && !y.fabric.Neighbors[x.fabric.PublicKey].Alive(now):
		return errNoAnswer
	}
	return nil
}
