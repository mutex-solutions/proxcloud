package pve

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The tunnel between two locations is a WireGuard fabric of Proxmox's own on one node of each, the gateway. Proxmox
// makes the key, keeps it and brings the interface back after a reboot. This file holds the cluster firewall rules that
// close a tunnel and the reading of the fabric; peeringscript.go holds the root command that makes it.

// peerFabric is the name of the fabric and of its interface on the gateway. Proxmox takes at most 8 characters.
const peerFabric = "pcwan"

// Tunnel is the other end of a tunnel, as one location sees it.
type Tunnel struct {
	RemoteID      string // the other location's service ID
	RemotePool    string // all tenant networks there
	RemoteAddress string // the IPv4 address this location sees of it
	Port          int    // where this location listens
	RemotePort    int    // where the other one is reached
	RemoteKey     string // its public key, "" while it has none
}

const tunnelComment = "proxcloud:tunnel:"

var tunnelRemote = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// canonicalTunnels checks what the rules are made of, and the remote port and key where they are given, and answers the
// tunnels with every value in the one form Proxmox and this package print.
func canonicalTunnels(tunnels []Tunnel) ([]Tunnel, error) {
	out := slices.Clone(tunnels)
	pools := make([]netip.Prefix, len(out))
	for i := range out {
		t := &out[i]
		if !tunnelRemote.MatchString(t.RemoteID) {
			return nil, fmt.Errorf("pve tunnel: %q is no ID of a location", t.RemoteID)
		}
		p, ok := remoteRange(t.RemotePool)
		if !ok {
			return nil, fmt.Errorf("pve tunnel: the network range of location %s must be an IPv4 range from /8 to /30, not %q", t.RemoteID, t.RemotePool)
		}
		pools[i], t.RemotePool = p, p.String()
		for j := range i {
			if out[j].RemoteID == t.RemoteID {
				return nil, fmt.Errorf("pve tunnel: location %s is given twice", t.RemoteID)
			}
			if pools[j].Overlaps(pools[i]) {
				return nil, fmt.Errorf("pve tunnel: the network ranges of locations %s and %s overlap", out[j].RemoteID, t.RemoteID)
			}
		}
	}
	for i := range out {
		t := &out[i]
		a, err := netip.ParseAddr(t.RemoteAddress)
		if err != nil || !a.Is4() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.As4()[0] == 0 || a.As4()[0] >= 224 {
			return nil, fmt.Errorf("pve tunnel: the address of location %s must be the IPv4 address of a host, not %q", t.RemoteID, t.RemoteAddress)
		}
		if slices.ContainsFunc(pools, func(p netip.Prefix) bool { return p.Contains(a) }) {
			return nil, fmt.Errorf("pve tunnel: the address %s of location %s is inside a network range that the tunnel carries", a, t.RemoteID)
		}
		t.RemoteAddress = a.String()
		if t.Port < 1 || t.Port > 65535 || t.RemotePort < 0 || t.RemotePort > 65535 {
			return nil, fmt.Errorf("pve tunnel: the UDP ports for location %s must be from 1 to 65535", t.RemoteID)
		}
		if t.RemoteKey != "" {
			if err := publicKey(t.RemoteKey); err != nil {
				return nil, fmt.Errorf("pve tunnel: the public key of location %s: %w", t.RemoteID, err)
			}
		}
	}
	return out, nil
}

// remoteRange reads a range that a tunnel can carry.
func remoteRange(s string) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(s)
	return p.Masked(), err == nil && p.Addr().Is4() && p.Bits() >= 8 && p.Bits() <= 30
}

// publicKey: 32 bytes in the one base64 form of them, and not the zero key, which WireGuard reads as none.
func publicKey(s string) error {
	raw, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(raw) != 32 || base64.StdEncoding.EncodeToString(raw) != s || [32]byte(raw) == [32]byte{} {
		return errors.New("it must be 32 bytes in base64")
	}
	return nil
}

// tunnelRules are the rules of one remote location. The DROPs close everything a tunnel could carry, both ways and to the
// nodes of this cluster. What a customer connected stands above them as an ACCEPT of a project (projectIsolationRules).
func tunnelRules(t Tunnel) []FirewallRule {
	c := tunnelComment + t.RemoteID
	return []FirewallRule{
		{Type: "in", Action: "ACCEPT", Proto: "udp", Source: t.RemoteAddress, DPort: strconv.Itoa(t.Port), Enable: 1, Comment: c},
		{Type: "forward", Action: "DROP", Source: t.RemotePool, Enable: 1, Comment: c},
		{Type: "forward", Action: "DROP", Dest: t.RemotePool, Enable: 1, Comment: c},
		{Type: "in", Action: "DROP", Source: t.RemotePool, Enable: 1, Comment: c},
	}
}

// wantedRules are the rules location t must have now: its own, and the DROPs of a former range that is in the rules and
// that its saved or running peer still has. The tunnel carries that range until the gateway command and an apply changed
// the peer. When that cannot be read the answer is the location's own rules and the error.
func (s *Service) wantedRules(ctx context.Context, t Tunnel, rules []FirewallRule) ([]FirewallRule, error) {
	want := tunnelRules(t)
	var former []netip.Prefix
	for _, r := range rules {
		if r.Comment != tunnelComment+t.RemoteID || r.Action != "DROP" {
			continue
		}
		if p, ok := remoteRange(cmp.Or(r.Source, r.Dest)); ok && p.String() != t.RemotePool && !slices.Contains(former, p) {
			former = append(former, p)
		}
	}
	if len(former) == 0 {
		return want, nil
	}
	used, err := s.C.peerRanges(ctx, t.RemoteID)
	if err != nil {
		return want, err
	}
	now := netip.MustParsePrefix(t.RemotePool)
	used = slices.DeleteFunc(used, func(p netip.Prefix) bool { return p.Bits() >= now.Bits() && now.Contains(p.Addr()) })
	for _, p := range former {
		if overlap(used, []netip.Prefix{p}) {
			old := t
			old.RemotePool = p.String()
			want = append(want, tunnelRules(old)[1:]...)
		}
	}
	return want, nil
}

// narrowed reports a rule that does less than its visible half says, because somebody limited it by hand.
func narrowed(r FirewallRule) bool {
	return r.Iface != "" || r.Macro != "" || r.SPort != "" || r.ICMPType != ""
}

// EnsureTunnelRules brings the cluster firewall to the rules of these tunnels and reads them back: nil only when all of
// them are in place and nothing opens them. A changed rule is replaced, the new one first. The DROPs of a former range
// stay while a saved or running peer has it; the first call after the apply takes them away, in the order of
// RemoveTunnelRules. The ACCEPTs of projects into
// a remote range belong above its DROPs; Proxmox adds a rule on top only, so those that a new DROP covers are added once
// more and their lower copy goes. Rules of a location that is not given stay as they are: whoever knows that its tunnel
// is gone calls RemoveTunnelRules. Repeated, it writes nothing. The caller holds the SDN apply lock.
func (s *Service) EnsureTunnelRules(ctx context.Context, tunnels []Tunnel) error {
	tunnels, err := canonicalTunnels(tunnels)
	if err != nil {
		return err
	}
	rules, err := s.C.ListClusterFirewallRules(ctx)
	if err != nil {
		return err
	}
	var stale []FirewallRule
	var unread error
	former := make([][]FirewallRule, len(tunnels)) // the DROPs of ranges that nothing has any more
	for n, t := range tunnels {
		want, err := s.wantedRules(ctx, t, rules)
		unread = errors.Join(unread, err)
		found := make([]bool, len(want))
		var add []FirewallRule
		for _, r := range rules {
			if r.Comment != tunnelComment+t.RemoteID {
				continue
			}
			i := slices.IndexFunc(want, func(w FirewallRule) bool { return sameLiveRule(w, r) })
			if _, ok := remoteRange(cmp.Or(r.Source, r.Dest)); ok && r.Action == "DROP" && !dropsRange(want, r) {
				former[n] = append(former[n], r)
				continue
			}
			if i < 0 || found[i] {
				stale = append(stale, r)
				continue
			}
			// deleteClusterRule takes the lowest of equal rules, so the first one decides for all of them.
			if found[i] = true; narrowed(r) {
				stale, add = append(stale, r), append(add, want[i])
			}
		}
		for i, w := range want {
			if !found[i] {
				add = append(add, w)
			}
		}
		for _, r := range add {
			if err := s.C.AddClusterFirewallRule(ctx, r); err != nil {
				return err
			}
		}
	}
	if unread != nil { // what is missing was added, and nothing goes that could still be needed
		return unread
	}
	for _, r := range stale {
		if err := s.deleteClusterRule(ctx, r); err != nil {
			return err
		}
	}
	for n, t := range tunnels {
		if len(former[n]) == 0 {
			continue
		}
		accept := tunnelRules(t)[0]
		err := s.deleteClusterRule(ctx, accept)
		var want []FirewallRule
		if err == nil {
			want, err = s.wantedRules(ctx, t, rules)
		}
		for _, r := range former[n] {
			if err == nil && !dropsRange(want, r) {
				err = s.deleteClusterRule(ctx, r)
			}
		}
		if err = errors.Join(err, s.C.AddClusterFirewallRule(ctx, accept)); err != nil {
			return err
		}
	}
	if err := s.liftPeerAccepts(ctx, tunnels); err != nil {
		return err
	}
	return s.CheckTunnelRules(ctx, tunnels)
}

// dropsRange reports whether a DROP of rules is for the range of the DROP r.
func dropsRange(rules []FirewallRule, r FirewallRule) bool {
	return slices.ContainsFunc(rules, func(w FirewallRule) bool {
		return w.Action == "DROP" && cmp.Or(w.Source, w.Dest) == cmp.Or(r.Source, r.Dest)
	})
}

// liftPeerAccepts puts every ACCEPT of a project that a DROP of these tunnels shadows on top. It goes by the places in
// the list and not by what this call added, so it also ends what an interrupted call began.
func (s *Service) liftPeerAccepts(ctx context.Context, tunnels []Tunnel) error {
	rules, err := s.C.ListClusterFirewallRules(ctx)
	if err != nil {
		return err
	}
	for i, r := range rules {
		if !slices.ContainsFunc(tunnels, func(t Tunnel) bool { return shutAccept(rules, i, t) }) {
			continue
		}
		// An equal rule further up stands above the DROPs (a call stopped between the two steps) or was just put there.
		if !slices.ContainsFunc(rules[:i], func(o FirewallRule) bool { return sameLiveRule(o, r) }) {
			if err := s.C.AddClusterFirewallRule(ctx, r); err != nil {
				return err
			}
		}
		if err := s.deleteClusterRule(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// shutAccept reports whether rule i is an enabled forward ACCEPT of a project that stands below a DROP of t for its traffic.
func shutAccept(rules []FirewallRule, i int, t Tunnel) bool {
	r := rules[i]
	return r.Type == "forward" && r.Action == "ACCEPT" && r.Enable == 1 && isProjectIsolationRule(r) &&
		slices.ContainsFunc(rules[:i], func(d FirewallRule) bool { return d.Comment == tunnelComment+t.RemoteID && shadows(d, r) })
}

// CheckTunnelRules is the read-only test of EnsureTunnelRules: every rule of these tunnels is there and enabled, none of
// theirs opens something else, as the one of a former port, no other forward ACCEPT than a project's stands above a
// DROP and can let traffic of that remote range pass, and no ACCEPT of a project is without effect below one.
func (s *Service) CheckTunnelRules(ctx context.Context, tunnels []Tunnel) error {
	tunnels, err := canonicalTunnels(tunnels)
	if err != nil {
		return err
	}
	rules, err := s.C.ListClusterFirewallRules(ctx)
	if err != nil {
		return err
	}
	groups := map[string][]FirewallRule{}
	for _, t := range tunnels {
		want, err := s.wantedRules(ctx, t, rules)
		if err != nil {
			return err
		}
		for _, r := range rules {
			if r.Comment == tunnelComment+t.RemoteID && r.Enable == 1 && r.Action != "DROP" && !sameLiveRule(r, want[0]) {
				return fmt.Errorf("pve tunnel: rule %d of the cluster firewall (%s) opens something that location %s does not need now", r.Pos, r.Comment, t.RemoteID)
			}
		}
		for i, r := range rules {
			if shutAccept(rules, i, t) && slices.IndexFunc(rules, func(o FirewallRule) bool { return sameLiveRule(o, r) }) == i {
				return fmt.Errorf("pve tunnel: rule %d of the cluster firewall (%s) stands below a DROP of location %s and has no effect", r.Pos, r.Comment, t.RemoteID)
			}
		}
		for _, w := range want {
			i := slices.IndexFunc(rules, func(r FirewallRule) bool { return sameLiveRule(r, w) && !narrowed(r) })
			if i < 0 {
				return fmt.Errorf("pve tunnel: the %s %s rule %s%s is not in place in the cluster firewall", w.Type, w.Action, tunnelComment, t.RemoteID)
			}
			if w.Type != "forward" {
				continue
			}
			for _, r := range rules[:i] {
				if r.Enable != 1 || isProjectIsolationRule(r) {
					continue
				}
				inner := []FirewallRule{r}
				if r.Type == "group" { // a security group put into the cluster's list can hold forward rules too
					var ok bool
					if inner, ok = groups[r.Action]; !ok {
						if inner, err = s.C.ListFirewallRules(ctx, r.Action); err != nil {
							return err
						}
						groups[r.Action] = inner
					}
				}
				for _, a := range inner {
					if a.Type == "forward" && a.Action == "ACCEPT" && a.Enable == 1 && opens(a, w) {
						return fmt.Errorf("pve tunnel: rule %d of the cluster firewall (%q) accepts forwarded traffic and stands above the DROP of %s: "+
							"move it below, or give it source and destination addresses outside that range", r.Pos, r.Comment, cmp.Or(w.Source, w.Dest))
					}
				}
			}
		}
	}
	return nil
}

// opens reports whether ACCEPT a can take a packet that the forward DROP d, which names one side only, is there for. A
// list that is empty stands for every address. What is no list of IPv4 addresses, as an IP set or an alias, can hold any.
func opens(a, d FirewallRule) bool {
	if ipv6Only(a.Source) || ipv6Only(a.Dest) {
		return false
	}
	list, pool := a.Source, d.Source
	if pool == "" {
		list, pool = a.Dest, d.Dest
	}
	if list == "" {
		return true
	}
	nets, err := toCIDRs(strings.Split(list, ","))
	return err != nil || overlap(nets, []netip.Prefix{netip.MustParsePrefix(pool)})
}

func ipv6Only(list string) bool {
	return !slices.ContainsFunc(strings.Split(list, ","), func(c string) bool {
		addr, _, _ := strings.Cut(strings.TrimSpace(c), "/")
		a, err := netip.ParseAddr(addr)
		return err != nil || !a.Is6()
	})
}

// TunnelNames is what the tunnel rules of one location name: the ranges of its DROPs and the addresses of its ACCEPTs.
type TunnelNames struct{ Ranges, Addresses []string }

// TunnelRemotes lists the locations that have a tunnel rule here, whatever its state, by the ID in their rules.
func (s *Service) TunnelRemotes(ctx context.Context) (map[string]TunnelNames, error) {
	rules, err := s.listedRules(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]TunnelNames{}
	for _, r := range rules {
		id, ok := strings.CutPrefix(r.Comment, tunnelComment)
		if !ok || id == "" {
			continue
		}
		n := out[id]
		switch pool := cmp.Or(r.Source, r.Dest); {
		case r.Action == "DROP" && !slices.Contains(n.Ranges, pool):
			n.Ranges = append(n.Ranges, pool)
		case r.Action == "ACCEPT":
			n.Addresses = append(n.Addresses, r.Source)
		}
		out[id] = n
	}
	return out, nil
}

// RemoveTunnelRules deletes the rules of one location. Only for a location whose range no saved and no running peer of the
// fabric has (PeeringFabric): without the DROPs its tunnel would be open.
//
// A gateway command from before may save that peer at this moment, and it does not know the portal's lock. So the ACCEPTs
// go first, then the fabric is read, and only then the DROPs go. The command saves the location, looks for the ACCEPT and
// the DROPs, and only then makes it a peer: one of the two sees the other. When the location is there, as a peer or not,
// its DROPs never went, the ACCEPTs come back and the answer is an error.
func (s *Service) RemoveTunnelRules(ctx context.Context, remoteID string) error {
	rules, err := s.C.ListClusterFirewallRules(ctx)
	if err != nil {
		return err
	}
	rules = slices.DeleteFunc(rules, func(r FirewallRule) bool { return r.Comment != tunnelComment+remoteID })
	var back []FirewallRule
	for _, r := range rules {
		if r.Action == "DROP" {
			continue
		}
		if err := s.deleteClusterRule(ctx, r); err != nil {
			return err
		}
		if r.Enable == 1 {
			back = append(back, r)
		}
	}
	used, err := s.C.peerRanges(ctx, remoteID)
	if err == nil && len(used) > 0 {
		for _, r := range rules {
			if p, ok := remoteRange(cmp.Or(r.Source, r.Dest)); r.Action == "DROP" && (!ok || overlap(used, []netip.Prefix{p})) {
				err = fmt.Errorf("pve tunnel: the fabric has location %s with a range of its rules, so they stay", remoteID)
				break
			}
		}
	}
	if err != nil {
		for _, r := range back {
			err = errors.Join(err, s.C.AddClusterFirewallRule(ctx, r))
		}
		return err
	}
	for _, r := range rules {
		if r.Action != "DROP" {
			continue
		}
		if err := s.deleteClusterRule(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// PeerNodeName is the name of a location's node in the fabric. Proxmox takes the names a host can have. Such a name stays
// as it is: it stands for a location that the portal no longer knows.
func PeerNodeName(serviceID string) string {
	if peerNode.MatchString(serviceID) {
		return serviceID
	}
	sum := sha256.Sum256([]byte(serviceID))
	return "loc" + hex.EncodeToString(sum[:6])
}

var peerNode = regexp.MustCompile(`^loc[0-9a-f]{12}$`)

// PeeringFabric is what Proxmox says about the tunnel fabric of one gateway.
type PeeringFabric struct {
	// Exists: the fabric is saved, or still running after it was taken out of the saved configuration.
	Exists bool
	// Foreign: the fabric has another type, a node that is neither the gateway nor a location, an interface of somebody
	// else, or one with settings that the gateway command never writes, as an address. Nothing of it may be changed.
	Foreign bool
	// PublicKey and Port are the gateway's, of the saved configuration, or of the running one when nothing is saved.
	PublicKey string
	Port      int
	// Peers and Running are the peers of the gateway, saved and running, by PeerNodeName.
	Peers, Running map[string]FabricPeer
	// Ranges are those of all locations in both configurations, also of one that the gateway does not name as a peer yet.
	Ranges []string
	// Neighbors is what WireGuard on the gateway says, by public key.
	Neighbors map[string]Neighbor
}

// FabricPeer is one location in the fabric's configuration.
type FabricPeer struct {
	Key, Endpoint string
	AllowedIPs    []string
	// NoRoute: somebody told Proxmox to make no route for this peer. WireGuard still answers and nothing gets there. The
	// gateway command never sets it and takes it away.
	NoRoute bool
}

// Neighbor is the live state of one peer.
type Neighbor struct {
	Status    string // active, idle or down
	Handshake time.Time
}

// Alive: the peer answered in the last three minutes, after which WireGuard gives a session up.
func (n Neighbor) Alive(now time.Time) bool {
	return n.Status == "active" && !n.Handshake.IsZero() && now.Sub(n.Handshake) <= 3*time.Minute
}

// PeeringFabric reads the saved and the running fabric and the live state of its peers on node. No fabric is the zero
// value and no error. When only the live state cannot be read, because the node does not answer, the error comes with
// the configuration, which every node of the cluster knows.
func (c *Client) PeeringFabric(ctx context.Context, node string) (PeeringFabric, error) {
	var out PeeringFabric
	saved, err := c.peerFabric(ctx, node, false)
	if err != nil {
		return PeeringFabric{}, err
	}
	running, err := c.peerFabric(ctx, node, true)
	if err != nil {
		return PeeringFabric{}, err
	}
	if !saved.exists && !running.exists {
		return out, nil
	}
	out = PeeringFabric{Exists: true, Foreign: saved.foreign || running.foreign, PublicKey: saved.key, Port: saved.port,
		Peers: saved.peers, Running: running.peers, Ranges: slices.Concat(saved.ranges, running.ranges)}
	if !saved.exists {
		out.PublicKey, out.Port = running.key, running.port
	}
	if !running.exists {
		return out, nil
	}
	var live []struct {
		Status    string      `json:"status"`
		Key       string      `json:"public-key"`
		Handshake json.Number `json:"latest-handshake"` // absent before the first one
	}
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/sdn/fabrics/"+peerFabric+"/neighbors", nil, &live); err != nil {
		return out, fmt.Errorf("pve tunnel: the state of the peers on node %s: %w", node, err)
	}
	out.Neighbors = map[string]Neighbor{}
	for _, l := range live {
		n := Neighbor{Status: l.Status}
		if at, err := l.Handshake.Int64(); err == nil && at > 0 {
			n.Handshake = time.Unix(at, 0)
		}
		if l.Key != "" {
			out.Neighbors[l.Key] = n
		}
	}
	return out, nil
}

type fabricConfig struct {
	exists, foreign bool
	key             string
	port            int
	peers           map[string]FabricPeer
	ranges          []string
}

type fabricNode struct {
	ID         string   `json:"node_id"`
	Role       string   `json:"role"`
	PublicKey  string   `json:"public_key"`
	Endpoint   string   `json:"endpoint"`
	AllowedIPs []string `json:"allowed_ips"`
	Interfaces []string `json:"interfaces"`
	Peers      []string `json:"peers"`
}

// fabricNodes reads one of the two configurations of the fabric: its protocol, "" when there is no fabric, and the nodes
// the token may see. It fails when node is not among them and the token may not see it: Proxmox leaves such nodes out
// without a word, and a peer that is only hidden must not pass for one that is gone. So does a fabric that one read has and
// the other has not.
func (c *Client) fabricNodes(ctx context.Context, node string, running bool) (protocol string, nodes []fabricNode, err error) {
	form := formVals{"running": pbool(running)}.values()
	type fabric struct {
		ID       string `json:"id"`
		Protocol string `json:"protocol"`
	}
	var fabrics []fabric
	if err := c.get(ctx, "/cluster/sdn/fabrics/fabric", form, &fabrics); err != nil {
		return "", nil, err
	}
	i := slices.IndexFunc(fabrics, func(f fabric) bool { return f.ID == peerFabric })
	err = c.get(ctx, "/cluster/sdn/fabrics/node/"+peerFabric, form, &nodes)
	if i < 0 {
		// The list leaves out what the token may not see. Proxmox checks the right before it looks for the fabric, so only its
		// "does not exist" proves that there is none. Any other answer leaves open what a peer still has.
		switch {
		case IsNotFound(err):
			return "", nil, nil
		case err == nil:
			err = fmt.Errorf("pve tunnel: Proxmox does not list the fabric %s and answers with its nodes: it changed just now, or the token may not see all of it", peerFabric)
		}
		return "", nil, err
	}
	if err != nil {
		return "", nil, err
	}
	if !slices.ContainsFunc(nodes, func(n fabricNode) bool { return n.ID == node }) {
		can, err := c.Permissions(ctx, "/nodes/"+node)
		if err != nil {
			return "", nil, err
		}
		if !can["Sys.Audit"] && !can["Sys.Modify"] {
			return "", nil, fmt.Errorf("pve tunnel: the token cannot tell whether %s is in the fabric %s: it lacks Sys.Audit on /nodes/%[1]s", node, peerFabric)
		}
	}
	return fabrics[i].Protocol, nodes, nil
}

// peerRanges are the ranges the peer of a location has, saved or running. A node of it that the gateway does not name
// counts too.
func (c *Client) peerRanges(ctx context.Context, remoteID string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	name := PeerNodeName(remoteID)
	for _, running := range []bool{false, true} {
		_, nodes, err := c.fabricNodes(ctx, name, running)
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if n.ID != name {
				continue
			}
			for _, a := range n.AllowedIPs {
				p, err := netip.ParsePrefix(a)
				if err != nil {
					return nil, fmt.Errorf("pve tunnel: the range %q of the peer %s cannot be read", a, name)
				}
				out = append(out, p.Masked())
			}
		}
	}
	return out, nil
}

// peerFabric reads one of the two configurations of the fabric as the gateway has it.
func (c *Client) peerFabric(ctx context.Context, gateway string, running bool) (fabricConfig, error) {
	var out fabricConfig
	protocol, nodes, err := c.fabricNodes(ctx, gateway, running)
	if err != nil || protocol == "" {
		return out, err
	}
	out.exists, out.foreign, out.peers = true, protocol != "wireguard", map[string]FabricPeer{}
	known := map[string]FabricPeer{}
	var refs []string
	for _, n := range nodes {
		switch {
		case n.ID == gateway && n.Role == "internal":
			for _, s := range n.Interfaces {
				v := propertyString(s)
				if v["name"] != peerFabric {
					out.foreign = true
					continue
				}
				for k := range v {
					out.foreign = out.foreign || !slices.Contains([]string{"name", "listen_port", "mtu", "public_key"}, k)
				}
				out.key = v["public_key"]
				out.port, _ = strconv.Atoi(v["listen_port"])
			}
			refs = n.Peers
		case n.ID != gateway && n.Role == "external" && peerNode.MatchString(n.ID):
			known[n.ID] = FabricPeer{Key: n.PublicKey, Endpoint: n.Endpoint, AllowedIPs: n.AllowedIPs}
			out.ranges = append(out.ranges, n.AllowedIPs...)
		default:
			out.foreign = true
		}
	}
	// A location that the gateway does not name as a peer is no part of the tunnel. Its range still counts.
	for _, s := range refs {
		v := propertyString(s)
		p, ok := known[v["node"]]
		switch {
		case ok:
			if v["endpoint"] != "" {
				p.Endpoint = v["endpoint"]
			}
			p.NoRoute = slices.Contains([]string{"1", "true", "yes", "on"}, strings.ToLower(v["skip_route_generation"]))
			out.peers[v["node"]] = p
		case !out.foreign:
			return fabricConfig{}, fmt.Errorf("pve tunnel: the fabric %s names the peer %q, which the token cannot read", peerFabric, v["node"])
		}
	}
	return out, nil
}

// propertyString reads Proxmox's "key=value,key=value".
func propertyString(s string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}
