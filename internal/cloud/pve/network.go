package pve

// network.go — tenant L3 self-service over PVE SDN. The user only ever sees
// {name, CIDR, gateway mode, DHCP, SNAT}; the vnet id (≤8 chars) and the
// zone kind are platform implementation detail — that id ceiling is precisely the
// "hide L2" mechanism: users see the alias, never the wire.
//
// Ownership: vnets have NO pool scoping in Proxmox. The vnet alias carries the
// marker "st:<projectID>:<name>" — the sync lists only matching vnets, and every
// mutation re-verifies the alias against the caller's project (the dbaas
// ownership-label discipline).
//
// ⚠ SDN apply (PUT /cluster/sdn) is cluster-global, and two at once collide on the
// nodes (sdn.go): the PLATFORM serializes it (pgdoc lock "sdn-apply"); everything
// here only stages + applies, it never locks.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// ZoneConfig is one admin-configured zone (config.network.zones.<key>).
type ZoneConfig struct {
	Key        string // the PVE zone id (≤8 chars, validated at config save)
	Kind       string // "evpn" (the "overlay" default) | "vlan" | "simple"
	Bridge     string // vlan: the underlying bridge
	VlanMin    int    // vlan: tag range
	VlanMax    int
	Controller string   // evpn: controller id (defaults to Key)
	ASN        int      // evpn
	Peers      []string // evpn
	ExitNodes  []string // evpn: gateway/SNAT nodes
	VRFVxlan   int      // evpn: vrf VNI
	MTU        int      // evpn: usually 1450
	// NoDHCP (simple; config.network.zones.<key>.dhcp: false): EnsureZone makes the zone without Proxmox's DHCP server,
	// so its networks get platform-assigned addresses and can hold tenant clusters and load balancers. A zone that
	// exists is never changed.
	NoDHCP bool
}

// Type is the PVE zone type the zone becomes: an empty kind and "overlay" are EVPN (EnsureZone).
func (z ZoneConfig) Type() string {
	if z.Kind == "" || z.Kind == "overlay" {
		return "evpn"
	}
	return z.Kind
}

// OwnershipAlias is the ownership marker — the ONE derivation. A vnet's alias goes through VnetAlias.
func OwnershipAlias(projectID, name string) string { return "st:" + projectID + ":" + name }

// vnetAliasMax and vnetPlainName are what Proxmox keeps of a vnet alias (pve-network, SDN/VnetPlugin.pm): 256
// characters of \w, space and some punctuation. On a write \w matches a letter of any language, but Proxmox reads its
// own file as bytes, where it matches ASCII alone, and leaves an alias out that does not match: the vnet then has no
// owner. A colon is left out here because one in front marks an encoded name.
const vnetAliasMax = 256

var vnetPlainName = regexp.MustCompile(`^[\w ()*+,\-./;<=>?@\[\]^]*$`)

// VnetAlias is the ownership marker of a vnet in the form Proxmox keeps: "st:<project>:<name>", and for a name it would
// refuse or lose "st:<project>::<name in base64url>". A name too long for the alias is cut (ValidNetworkName).
func VnetAlias(projectID, name string) string {
	alias := OwnershipAlias(projectID, name)
	if len(alias) <= vnetAliasMax && vnetPlainName.MatchString(name) && !strings.HasSuffix(name, " ") {
		return alias
	}
	for {
		alias = OwnershipAlias(projectID, ":"+base64.RawURLEncoding.EncodeToString([]byte(name)))
		if len(alias) <= vnetAliasMax || name == "" {
			return alias
		}
		_, last := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-last]
	}
}

// ValidNetworkName reports whether a vnet alias holds the whole name.
func ValidNetworkName(projectID, name string) bool {
	_, kept, _ := aliasProject(VnetAlias(projectID, name))
	return vnetName(kept) == name
}

// vnetName is the network's name out of the name part of its alias, in either form of VnetAlias.
func vnetName(kept string) string {
	if enc, ok := strings.CutPrefix(kept, ":"); ok {
		if name, err := base64.RawURLEncoding.DecodeString(enc); err == nil {
			return string(name)
		}
	}
	return kept
}

// aliasProject splits an ownership alias; ok=false for foreign/unmanaged vnets.
func aliasProject(alias string) (projectID, name string, ok bool) {
	if !strings.HasPrefix(alias, "st:") {
		return "", "", false
	}
	rest := alias[3:]
	i := strings.IndexByte(rest, ':')
	if i <= 0 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// EnsureZone stages the zone (and its EVPN controller) when missing. Idempotent;
// the caller applies.
func (s *Service) EnsureZone(ctx context.Context, z ZoneConfig) error {
	zones, err := s.C.ListSDNZones(ctx)
	if err != nil {
		return err
	}
	for _, existing := range zones {
		if existing.Zone == z.Key {
			return nil
		}
	}
	switch z.Kind {
	case "simple":
		params := map[string]string{"ipam": "pve"}
		if !z.NoDHCP {
			params["dhcp"] = "dnsmasq"
		}
		return s.C.CreateSDNZone(ctx, z.Key, "simple", params)
	case "vlan":
		if z.Bridge == "" {
			return fmt.Errorf("pve zone %s: vlan zone needs a bridge", z.Key)
		}
		return s.C.CreateSDNZone(ctx, z.Key, "vlan", map[string]string{"bridge": z.Bridge})
	case "evpn", "overlay", "":
		ctrl := z.Controller
		if ctrl == "" {
			ctrl = z.Key
		}
		ctrls, err := s.C.ListSDNControllers(ctx)
		if err != nil {
			return err
		}
		found := false
		for _, c := range ctrls {
			if c.Controller == ctrl {
				found = true
				break
			}
		}
		if !found {
			asn := z.ASN
			if asn == 0 {
				asn = 65000
			}
			if err := s.C.CreateSDNController(ctx, ctrl, "evpn", map[string]string{
				"asn":   strconv.Itoa(asn),
				"peers": strings.Join(z.Peers, ","),
			}); err != nil {
				return err
			}
		}
		vrf := z.VRFVxlan
		if vrf == 0 {
			vrf = 10000
		}
		mtu := z.MTU
		if mtu == 0 {
			mtu = 1450
		}
		params := map[string]string{
			"controller": ctrl,
			"vrf-vxlan":  strconv.Itoa(vrf),
			"mtu":        strconv.Itoa(mtu),
			"ipam":       "pve",
		}
		if len(z.ExitNodes) > 0 {
			params["exitnodes"] = strings.Join(z.ExitNodes, ",")
		}
		return s.C.CreateSDNZone(ctx, z.Key, "evpn", params)
	default:
		return fmt.Errorf("pve zone %s: unknown kind %q", z.Key, z.Kind)
	}
}

// A zone with a DHCP server rules out static allocation even on subnets without a DHCP range.
func (z SDNZone) hasDHCP() bool { return z.DHCP != "" }

// ZoneDHCP reports whether Proxmox hands out addresses in the networks of z. The live zone decides, as it does for a
// server's address (VnetStaticPoolFor): a subnet's dhcp-range does nothing in a zone without a DHCP server. A zone
// EnsureZone has yet to make gets one when it is simple and not NoDHCP.
func (s *Service) ZoneDHCP(ctx context.Context, z ZoneConfig) (bool, error) {
	zones, err := s.C.ListSDNZones(ctx)
	if err != nil {
		return false, err
	}
	for _, existing := range zones {
		if existing.Zone == z.Key {
			return existing.hasDHCP(), nil
		}
	}
	return z.Kind == "simple" && !z.NoDHCP, nil
}

// CreateNetworkReq drives CreateNetwork. CIDR is required here (the platform
// auto-carves before calling).
type CreateNetworkReq struct {
	ProjectID       string
	Name            string
	Zone            ZoneConfig
	CIDR            string
	Gateway         string // "" → first host of the CIDR
	DHCP            bool   // write a dhcp-range: only for a zone with a DHCP server (ZoneDHCP)
	SNAT            bool
	CustomerGateway bool // The first host is the guest's gateway, never an address on the node.
}

// NetworkResult is the staged network's identity.
type NetworkResult struct {
	Vnet    string
	CIDR    string
	Gateway string
	Tag     int
}

func (z ZoneConfig) freeVLAN(vnets []SDNVnet) (int, error) {
	used := map[int]bool{}
	for _, v := range vnets {
		if v.Zone == z.Key {
			used[v.Tag] = true
		}
	}
	for tag := z.VlanMin; tag <= z.VlanMax; tag++ {
		if tag > 0 && !used[tag] {
			return tag, nil
		}
	}
	return 0, conflictf("No free VLAN is left for a new network. Ask your operator")
}

// CreateNetwork stages vnet + subnet. The caller ensures the zone first, holds
// the sdn-apply lock, and applies after.
func (s *Service) CreateNetwork(ctx context.Context, req CreateNetworkReq) (*NetworkResult, error) {
	_, ipnet, err := net.ParseCIDR(req.CIDR)
	if err != nil {
		return nil, fmt.Errorf("pve network: bad cidr %q", req.CIDR)
	}
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	maxTag := 0
	for _, v := range vnets {
		taken[v.Vnet] = true
		// VXLAN VNIs are cluster-global (per-project EVPN zones share one VNI
		// space), so the max spans every zone; vlan tags never reach the floor.
		if v.Tag > maxTag {
			maxTag = v.Tag
		}
	}
	prefix := "v"
	if req.CustomerGateway {
		prefix = customerGatewayPrefix
	}
	vnetID := ""
	for range 8 {
		id := prefix + randBase36(5)
		if !taken[id] {
			vnetID = id
			break
		}
	}
	if vnetID == "" {
		return nil, fmt.Errorf("pve network: could not allocate a vnet id")
	}
	// Tag: vlan zones pick the next free tag in range; evpn/vxlan VNIs count up
	// from a high floor; simple zones carry none.
	tag := 0
	switch req.Zone.Kind {
	case "vlan":
		tag, err = req.Zone.freeVLAN(vnets)
		if err != nil {
			return nil, err
		}
	case "simple":
		// no tag
	default: // evpn/overlay
		tag = maxTag + 1
		if tag < 100000 {
			tag = 100000
		}
	}
	alias := VnetAlias(req.ProjectID, req.Name)
	if err := s.C.CreateSDNVnet(ctx, vnetID, req.Zone.Key, alias, tag); err != nil {
		return nil, err
	}
	gw := req.Gateway
	if gw == "" || req.CustomerGateway {
		gw = firstHost(ipnet)
	}
	// A VLAN keeps the site router's address on the subnet. On EVPN, writing the customer's
	// gateway would give the node that address. Neither network gets platform DHCP or SNAT.
	routed := req.Zone.Kind != "vlan" && !req.CustomerGateway
	sub := SubnetOpts{CIDR: req.CIDR, Gateway: gw, SNAT: req.SNAT && routed}
	if req.CustomerGateway {
		sub.Gateway = ""
	}
	if req.DHCP && routed {
		sub.DHCPStart, sub.DHCPEnd = dhcpRange(ipnet, gw)
	}
	if err := s.C.CreateSDNSubnet(ctx, vnetID, sub); err != nil {
		// Roll the staged vnet back so a failed create leaves nothing pending.
		_ = s.C.DeleteSDNVnet(ctx, vnetID)
		return nil, err
	}
	return &NetworkResult{Vnet: vnetID, CIDR: req.CIDR, Gateway: gw, Tag: tag}, nil
}

// DeleteNetwork stages the removal of a vnet + its subnets, verifying the
// ownership alias first. The caller holds the lock and applies.
func (s *Service) DeleteNetwork(ctx context.Context, projectID, vnetID string) error {
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return err
	}
	found := false
	for _, v := range vnets {
		if v.Vnet == vnetID {
			if pid, _, ok := aliasProject(v.Alias); !ok || pid != projectID {
				return fmt.Errorf("pve network: vnet %s is not owned by project %s", vnetID, projectID)
			}
			found = true
			break
		}
	}
	if !found {
		return nil // already gone
	}
	subs, err := s.C.ListSDNSubnets(ctx, vnetID)
	if err != nil {
		return err
	}
	if err := s.revokeSubnetAccess(ctx, projectID, subs); err != nil {
		return err
	}
	for _, sub := range subs {
		if err := s.C.DeleteSDNSubnet(ctx, vnetID, sub.Subnet); err != nil {
			return err
		}
	}
	return s.C.DeleteSDNVnet(ctx, vnetID)
}

// LostNetworkOwners finds the vnets of a project's NETWORK rows that have no alias at all, and answers the alias each one
// had, by vnet id: Proxmox dropped the marker of a network whose name has a letter outside ASCII (VnetAlias). The row is
// the proof of the owner: it names the vnet and its zone, and one of the vnet's subnets when it still lists any (a
// delete that failed took them off). A vnet with another alias is somebody's and is never named. A marker that was
// staged and not applied counts as lost: until the apply, a delete of the vnet reads as somebody's (foreignSDNEdits).
func (s *Service) LostNetworkOwners(ctx context.Context, projectID string, rows []cloud.CloudResource) (map[string]string, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	var vnets []SDNVnet // as applied, with what waits for an apply in Pending
	if err := s.C.get(ctx, "/cluster/sdn/vnets", url.Values{"pending": {"1"}}, &vnets); err != nil {
		return nil, err
	}
	lost := map[string]string{}
	for i := range rows {
		row := &rows[i]
		net, _ := row.Data["network"].(map[string]any)
		name, _ := net["name"].(string)
		alias := VnetAlias(projectID, name)
		if row.Type != cloud.TypeNetwork || row.ProjectID != projectID || !slices.ContainsFunc(vnets, func(v SDNVnet) bool {
			pending, _ := v.Pending.(map[string]any)
			staged, waits := pending["alias"]
			return v.Vnet == row.ExternalID && v.Zone == networkZone(row) && v.Alias == "" && (v.State == "" || v.State == "changed") &&
				(!waits || staged == alias)
		}) {
			continue
		}
		if cidrs := NetworkCIDRs(row); len(cidrs) > 0 {
			subs, err := s.C.ListSDNSubnets(ctx, row.ExternalID)
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(subs, func(sub SDNSubnet) bool { return slices.Contains(cidrs, sub.CIDR) }) {
				continue
			}
		}
		lost[row.ExternalID] = alias
	}
	return lost, nil
}

// RestoreNetworkOwners writes the marker back on the vnets LostNetworkOwners finds, and applies when there was one. The
// caller holds the sdn-apply lock.
func (s *Service) RestoreNetworkOwners(ctx context.Context, projectID string, rows []cloud.CloudResource) error {
	lost, err := s.LostNetworkOwners(ctx, projectID, rows)
	if err != nil || len(lost) == 0 {
		return err
	}
	if err := s.BeforeApply(ctx); err != nil {
		return err
	}
	for vnet, alias := range lost {
		if err := s.C.SetSDNVnetAlias(ctx, vnet, alias); err != nil {
			return err
		}
		slog.Info("pve network: owner marker written back", "vnet", vnet, "project", projectID)
	}
	return s.ApplyAndWait(ctx)
}

// TeardownProjectNetworks stages removal of every vnet the project owns, removes its
// isolation ACCEPT at once, and reports whether anything was staged. Project teardown:
// the pool's VMs are already gone. The caller holds the sdn-apply lock and applies.
// A project without networks is not held up while network changes are paused (BeforeApply).
func (s *Service) TeardownProjectNetworks(ctx context.Context, projectID string) (bool, error) {
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return false, err
	}
	staged := false
	for _, v := range vnets {
		if pid, _, ok := aliasProject(v.Alias); !ok || pid != projectID {
			continue
		}
		if !staged {
			if err := s.BeforeApply(ctx); err != nil {
				return false, err
			}
			// At once: else each delete would write the rules of the networks that are left (revokeSubnetAccess).
			if err := s.setProjectIsolation(ctx, projectID, "", nil); err != nil {
				return false, err
			}
		}
		if err := s.DeleteNetwork(ctx, projectID, v.Vnet); err != nil {
			return staged, err
		}
		staged = true
	}
	return staged, s.setProjectIsolation(ctx, projectID, "", nil)
}

// maxProjectSubnets bounds the number of source/destination rule pairs one project can add.
const maxProjectSubnets = 128

// SubnetCIDRs lists every subnet CIDR on the cluster, including foreign vnets, for the overlap check.
func (s *Service) SubnetCIDRs(ctx context.Context) ([]string, error) {
	return s.SubnetCIDRsForCreate(ctx, "")
}

// SubnetCIDRsForCreate also enforces the subnet limit for the project adding a subnet. The caller holds
// the SDN apply lock so concurrent creates cannot use the same budget or range.
func (s *Service) SubnetCIDRsForCreate(ctx context.Context, projectID string) ([]string, error) {
	return s.NetworkCIDRsForCreate(ctx, projectID, ZoneConfig{})
}

// NetworkCIDRsForCreate also checks that a new VLAN network fits before the caller stages the zone.
func (s *Service) NetworkCIDRsForCreate(ctx context.Context, projectID string, zone ZoneConfig) ([]string, error) {
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return nil, err
	}
	if zone.Kind == "vlan" {
		if _, err := zone.freeVLAN(vnets); err != nil {
			return nil, err
		}
	}
	var out []string
	count := 0
	for _, v := range vnets {
		if v.State == "deleted" {
			continue
		}
		subs, err := s.C.ListSDNSubnets(ctx, v.Vnet)
		if err != nil {
			return nil, err
		}
		owner, _, owned := aliasProject(v.Alias)
		for _, sub := range subs {
			out = append(out, sub.CIDR)
			if owned && owner == projectID && sub.State != "deleted" {
				count++
			}
		}
		if count >= maxProjectSubnets {
			return nil, conflictf("This project has reached the limit of %d subnets on this Proxmox provider", maxProjectSubnets)
		}
	}
	return out, nil
}

// --- tenant isolation (decision 4) ---
//
// Two models, both keyed off config.network.isolation:
//   - "shared" (default): every tenant vnet lives in the one default zone, one
//     routing domain. Non-overlapping, in-pool CIDRs are enforced by the platform at
//     create, so the cluster firewall rules below can tell tenants apart by address.
//   - "evpn-per-project": each project gets its own EVPN zone (= its own VRF),
//     id ZoneIDFor(projectID). The same cluster rules still apply: exit nodes leak
//     every VRF into the default table, so the VRF alone is not a wall.

const (
	IsolationShared = "shared"
	IsolationEVPN   = "evpn-per-project"
)

// isolationComment marks the platform-managed cluster firewall rules; a project's own rules
// add ":<projectID>" (operator rules are left alone).
const isolationComment = "proxcloud:isolation"

// isolationOwner is the comment of this portal's provider-wide rules, the only ones it rewrites.
// A cluster normally has one portal, which then owns its rules outright: a changed pool or
// blocked list replaces them. A portal with another pool prefix keeps its own set, so nobody
// deletes the DROPs protecting someone else's tenants. The default prefix keeps the bare comment:
// clusters already running need no migration.
func (s *Service) isolationOwner() string {
	if s.PoolPrefix == "" || s.PoolPrefix == "pc-" {
		return isolationComment
	}
	return isolationComment + "/" + s.PoolPrefix
}

// ZoneIDFor is the project's EVPN zone id: "p" + 7 base36 chars of
// sha256(projectID) — 8 chars, PVE's zone-id ceiling. Deterministic, so no DB row.
func ZoneIDFor(projectID string) string {
	sum := sha256.Sum256([]byte(projectID))
	n := binary.BigEndian.Uint64(sum[:8]) % 78364164096 // 36^7
	id := strconv.FormatUint(n, 36)
	return "p" + strings.Repeat("0", 7-len(id)) + id
}

// EnsureProjectZone stages the project's EVPN zone (idempotent). tmpl is the
// admin's default EVPN zone (asn/peers/exitnodes/mtu); controller overrides its
// controller so every project zone shares one. The VRF VNI is the next free one.
// Collision check: an existing zone with our id must be evpn and hold only this
// project's vnets. A zone whose delete is staged runs until an apply: it comes back with
// every value it runs with, since another one would read as somebody's edit and pause the
// whole site (foreignSDNEdits). The caller holds the sdn-apply lock and applies.
func (s *Service) EnsureProjectZone(ctx context.Context, projectID string, tmpl ZoneConfig, controller string) (ZoneConfig, error) {
	switch tmpl.Kind {
	case "evpn", "overlay", "":
	default:
		return ZoneConfig{}, fmt.Errorf("pve: per-project isolation needs an evpn default zone, got %q", tmpl.Kind)
	}
	id := ZoneIDFor(projectID)
	z := tmpl
	z.Key, z.Kind = id, "evpn"
	z.Controller = controller
	if z.Controller == "" {
		z.Controller = tmpl.Controller
	}
	if z.Controller == "" {
		z.Controller = tmpl.Key // EnsureZone's own default — never the per-project id
	}
	zones, err := s.C.ListSDNZones(ctx)
	if err != nil {
		return ZoneConfig{}, err
	}
	owned := func(typ string, vnets []SDNVnet) error {
		if typ != "evpn" {
			return fmt.Errorf("pve zone %s: id collides with a %s zone", id, typ)
		}
		for _, v := range vnets {
			if v.Zone != id {
				continue
			}
			if pid, _, ok := aliasProject(v.Alias); !ok || pid != projectID {
				return fmt.Errorf("pve zone %s: id collides with another owner's zone", id)
			}
		}
		return nil
	}
	maxVRF := 0
	for _, existing := range zones {
		if existing.VRFVxlan > maxVRF {
			maxVRF = existing.VRFVxlan
		}
		if existing.Zone != id {
			continue
		}
		vnets, err := s.C.ListSDNVnets(ctx)
		if err != nil {
			return ZoneConfig{}, err
		}
		if err := owned(existing.Type, vnets); err != nil {
			return ZoneConfig{}, err
		}
		z.VRFVxlan = existing.VRFVxlan
		return z, nil
	}
	pending := url.Values{"pending": {"1"}}
	var running []VMConfig // rows with every option of the zone
	if err := s.C.get(ctx, "/cluster/sdn/zones", pending, &running); err != nil {
		return ZoneConfig{}, err
	}
	for _, row := range running {
		if row.Str("state") != "deleted" {
			continue
		}
		maxVRF = max(maxVRF, row.Int("vrf-vxlan")) // its project may take the number back
		if row.Str("zone") != id {
			continue
		}
		var vnets []SDNVnet
		if err := s.C.get(ctx, "/cluster/sdn/vnets", pending, &vnets); err != nil {
			return ZoneConfig{}, err
		}
		if err := owned(row.Str("type"), vnets); err != nil {
			return ZoneConfig{}, err
		}
		params := map[string]string{}
		for key := range row {
			if !slices.Contains([]string{"zone", "type", "state", "pending", "digest"}, key) && row.Str(key) != "" {
				params[key] = row.Str(key)
			}
		}
		z.VRFVxlan = row.Int("vrf-vxlan")
		return z, s.C.CreateSDNZone(ctx, id, "evpn", params)
	}
	// VRF VNIs stay below the vnet VNI floor (100000).
	z.VRFVxlan = max(maxVRF+1, 10000)
	return z, s.EnsureZone(ctx, z)
}

// DeleteProjectZoneIfEmpty stages removal of the project's EVPN zone once its
// last vnet is gone. Returns whether a delete was staged (the caller applies).
func (s *Service) DeleteProjectZoneIfEmpty(ctx context.Context, projectID string) (bool, error) {
	id := ZoneIDFor(projectID)
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return false, err
	}
	for _, v := range vnets {
		if v.Zone == id && v.State != "deleted" {
			return false, nil
		}
	}
	zones, err := s.C.ListSDNZones(ctx)
	if err != nil {
		return false, err
	}
	for _, z := range zones {
		if z.Zone == id && z.Type == "evpn" {
			if err := s.BeforeApply(ctx); err != nil {
				return false, err
			}
			return true, s.C.DeleteSDNZone(ctx, id)
		}
	}
	return false, nil
}

// IsolationBlocked combines the base and provider blocks for IPv4 isolation rules and internet sets.
// Keep malformed entries for validation and leave the provider's dual-stack list intact for other consumers.
func IsolationBlocked(base, blocked []string) []string {
	nets := slices.DeleteFunc(slices.Concat(base, blocked), func(raw string) bool {
		raw = strings.TrimSpace(raw)
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			p, _ := netip.ParsePrefix(raw)
			ip = p.Addr()
		}
		return ip.Is6() && !ip.Is4In6() && ip.Zone() == ""
	})
	slices.Sort(nets)
	return slices.Compact(nets)
}

// SandboxDropCIDRs lists the destinations of the sandbox FORWARD and IN DROPs. The exceptions above them
// do not open DNS, so the installation checks its resolvers against the same list.
func SandboxDropCIDRs(pool string, blocked []string) []string {
	return append([]string{pool}, blocked...)
}

// isolationRules is the provider-wide part of the isolation rule set, in the order wanted in
// the cluster firewall (first match wins): nothing from the pool reaches another address of the
// pool or a blocked network. Each project's own ACCEPTs sit above these (projectIsolationRules).
// They are cluster FORWARD rules because tenant traffic between subnets is routed by the node:
// lab-verified on PVE 9.2 and proxmox-firewall, vnet FORWARD rules only see frames switched
// inside one vnet bridge, and a routed packet never hits them. The IN rules cover the node's own
// addresses, which forward never sees: another tenant's gateway, and whatever a leaked VRF route
// reaches on an exit node.
// The sandbox networks (the platform's sandbox cluster workers, docs/managed-sandbox.md) are fenced
// both ways: the pool may not reach them, and they may reach neither the pool nor a blocked
// network. Their traffic to the management networks leaves through an exit node that SNATs it to a
// node address, so it has to drop here, before the rewrite. The one exception is allow: the "address:port"
// endpoints the workers' own VM firewall opens (registry, build bucket, portal wake), which may well sit on a
// management network (lab: the build bucket on 10.88.0.41:9000), accepted over TCP above the sandbox DROPs.
// Without it a build pod's fetch timed out on every connect while the VM firewall said yes.
// The second exception are the cluster flows of allow (SandboxClusterAllow): what a sandbox machine opens toward
// its own cluster. For a sandbox group of the platform cluster those destinations (the API address, the node range)
// are blocked networks by the installation's own Check, so the sandbox DROP names them. The forward chain sees
// every routed packet, and on a node with net.bridge.bridge-nf-call-iptables = 1 also the frames bridged between
// two guests of one bridge: there the DROP cut the machine off its cluster (lab, 2026-11-26) while its VM firewall
// said yes. They are ACCEPTs above the DROP and not holes in the DROP's destinations, for three reasons: a
// destination list cannot leave out a port, so a hole would open every port of the API address and the node range;
// each ACCEPT reads as one line "this range, this protocol, this port, these machines" right above the DROP it is
// the exception to, which stays the plain "sandbox to every blocked network"; and it is the form the endpoints
// already have. FORWARD only: the destinations are guests, and no rule here opens a port of a node's own (the IN
// DROP stays whole). Both layers render the same list (clusterFlows), so the VM firewall and these cannot drift.
// There is deliberately no blanket DROP source=pool: it would also drop internet egress (SNAT).
func isolationRules(pool string, blocked, sandbox []string, owner string, allow ...string) []FirewallRule {
	out := []FirewallRule{
		{Type: "forward", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: owner},
		{Type: "in", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: owner},
	}
	drop := func(src string, dst []string) {
		dest := strings.Join(dst, ",")
		out = append(out,
			FirewallRule{Type: "forward", Action: "DROP", Source: src, Dest: dest, Enable: 1, Comment: owner},
			FirewallRule{Type: "in", Action: "DROP", Source: src, Dest: dest, Enable: 1, Comment: owner},
		)
	}
	if dst := append(slices.Clone(blocked), sandbox...); len(dst) > 0 {
		drop(pool, dst)
	}
	if len(sandbox) > 0 {
		src := strings.Join(sandbox, ",")
		for _, ep := range sandboxEndpoints(allow) {
			for _, typ := range []string{"forward", "in"} {
				out = append(out, FirewallRule{Type: typ, Action: "ACCEPT", Proto: "tcp", Source: src, Dest: ep.Addr().String(),
					DPort: strconv.Itoa(int(ep.Port())), Enable: 1, Comment: owner})
			}
		}
		for _, fl := range clusterAccepts(allow, pool) {
			out = append(out, FirewallRule{Type: "forward", Action: "ACCEPT", Proto: fl[0], Source: src, Dest: fl[1], DPort: fl[2], Enable: 1, Comment: owner})
		}
		drop(src, SandboxDropCIDRs(pool, blocked))
	}
	return splitRules(out)
}

// splitRules writes a rule whose source or dest is longer than Proxmox takes (fwMaxAddrs) as one rule for each pair of
// parts, in its place. Together they match what the one rule would.
func splitRules(rules []FirewallRule) []FirewallRule {
	parts := func(list string) (out []string) {
		for len(list) > fwMaxAddrs {
			i := strings.LastIndexByte(list[:fwMaxAddrs+1], ',')
			if i < 0 {
				break
			}
			out, list = append(out, list[:i]), list[i+1:]
		}
		return append(out, list)
	}
	out := make([]FirewallRule, 0, len(rules))
	for _, r := range rules {
		dests := parts(r.Dest)
		for _, src := range parts(r.Source) {
			for _, dst := range dests {
				r.Source, r.Dest = src, dst
				out = append(out, r)
			}
		}
	}
	return out
}

// sandboxEndpoints parses "address:port" entries, sorted and without duplicates; an entry that is not an IPv4 address
// with a port is skipped (the VM firewall refuses it too, and the fence gate reports it), so a bad endpoint never
// stops the isolation of tenant networks.
func sandboxEndpoints(allow []string) []netip.AddrPort {
	var out []netip.AddrPort
	for _, a := range allow {
		ep, err := netip.ParseAddrPort(strings.TrimSpace(a))
		if err == nil && ep.Addr().Is4() && ep.Port() != 0 {
			out = append(out, ep)
		}
	}
	slices.SortFunc(out, func(a, b netip.AddrPort) int { return a.Compare(b) })
	return slices.Compact(out)
}

// clusterAccepts parses the cluster flows among the allow entries ("proto dest[,dest] [dport]", SandboxClusterAllow)
// as {proto, dest, dport}, in their order and each once. An entry that is no such flow is skipped (the endpoints are
// read by sandboxEndpoints), and so is one whose destination touches the tenant pool: no sandbox machine's cluster
// is a tenant's network.
func clusterAccepts(allow []string, pool string) [][3]string {
	tenant, _ := netip.ParsePrefix(pool)
	var out [][3]string
	for _, a := range allow {
		f := strings.Fields(a)
		if len(f) < 2 || len(f) > 3 || !slices.Contains([]string{"tcp", "udp", "icmp"}, f[0]) {
			continue
		}
		dest, err := toCIDRs(strings.Split(f[1], ","))
		ports, ok := portRanges(strings.Join(f[2:], ""))
		if err != nil || len(dest) == 0 || !ok || (len(ports) == 0) != (f[0] == "icmp") {
			continue
		}
		if tenant.IsValid() && overlap(dest, []netip.Prefix{tenant}) {
			slog.Warn("pve isolation: a sandbox cluster flow into the tenant pool is not opened", "flow", a)
			continue
		}
		fl := [3]string{f[0], strings.Join(cidrList(dest), ","), strings.Join(f[2:], "")}
		if !slices.Contains(out, fl) {
			out = append(out, fl)
		}
	}
	return out
}

// managementEndpoints drops the sandbox endpoints inside the tenant pool or an operator-blocked range (tenant): only a
// management-side endpoint may be opened to the sandbox networks, never a way into a tenant's network.
func managementEndpoints(allow, tenant []string) []string {
	var nets []netip.Prefix
	for _, c := range tenant {
		if p, err := netip.ParsePrefix(strings.TrimSpace(c)); err == nil {
			nets = append(nets, p.Masked())
		}
	}
	var out []string
	for _, a := range allow {
		ep, err := netip.ParseAddrPort(strings.TrimSpace(a))
		if err == nil && slices.ContainsFunc(nets, func(p netip.Prefix) bool { return p.Contains(ep.Addr()) }) {
			slog.Warn("pve isolation: a sandbox endpoint in a tenant range is not opened", "endpoint", a)
			continue
		}
		out = append(out, a)
	}
	return out
}

// projectIsolationRules let a project's subnets reach each other on every port, and of their own gateways DNS, DHCP and
// ping alone. A gateway address is an address of the node in every zone where Proxmox holds the gateway, so what the IN
// rules leave out (ssh, the Proxmox API, any other listener) falls to the IN DROP of the pool (isolationRules), or to
// retainedGatewayDrops for a subnet outside it.
// The IN rules decide nothing between two machines: Proxmox puts the datacenter's IN rules into the input chain of the
// node (table inet, chain cluster-in) and a machine's own rules into another table (bridge proxmox-firewall-guests)
// that never reads them; routed traffic is the forward chain's. Their destination is the subnets and not the gateway
// addresses: the input chain only sees addresses of the node, and the sync path knows the subnets alone.
// DHCP is the renewal, sent from the leased address. A machine without one asks as 0.0.0.0 to 255.255.255.255, which no
// rule here ever matched, accept or drop: the node's own rules and policy decide it.
func projectIsolationRules(projectID string, cidrs []string) []FirewallRule {
	if len(cidrs) == 0 {
		return nil // an empty source would mean "any"
	}
	own := strings.Join(cidrs, ",")
	c := isolationComment + ":" + projectID
	return splitRules([]FirewallRule{
		{Type: "forward", Action: "ACCEPT", Source: own, Dest: own, Enable: 1, Comment: c},
		{Type: "in", Action: "ACCEPT", Proto: "udp", Source: own, Dest: own, DPort: "53,67", Enable: 1, Comment: c},
		{Type: "in", Action: "ACCEPT", Proto: "tcp", Source: own, Dest: own, DPort: "53", Enable: 1, Comment: c},
		{Type: "in", Action: "ACCEPT", Proto: "icmp", Source: own, Dest: own, Enable: 1, Comment: c},
	})
}

// retainedGatewayDrops close the project's gateways where the IN DROP of the pool (isolationRules) does not: a network
// made under a former cidrPool keeps its range, and no provider-wide rule names it. None while every subnet is in the
// pool. They name the ports projectIsolationRules leave out instead of all, so their place among the ACCEPTs decides
// nothing: PVE adds a rule on top only, and one put back there cuts no DNS or DHCP.
// ponytail: tcp and udp alone; a node service on another IP protocol stays with the node's policy on such a network.
func retainedGatewayDrops(projectID, pool string, cidrs []string) []FirewallRule {
	p, err := netip.ParsePrefix(pool)
	if err != nil || !slices.ContainsFunc(cidrs, func(c string) bool {
		n, err := netip.ParsePrefix(c)
		return err == nil && !(p.Bits() <= n.Bits() && p.Contains(n.Addr()))
	}) {
		return nil
	}
	own, c := strings.Join(cidrs, ","), isolationComment+":"+projectID
	return splitRules([]FirewallRule{
		{Type: "in", Action: "DROP", Proto: "tcp", Source: own, Dest: own, DPort: "1:52,54:65535", Enable: 1, Comment: c},
		{Type: "in", Action: "DROP", Proto: "udp", Source: own, Dest: own, DPort: "1:52,54:66,68:65535", Enable: 1, Comment: c},
	})
}

func sameRule(a, b FirewallRule) bool {
	return a.Type == b.Type && a.Action == b.Action && a.Proto == b.Proto && a.Source == b.Source && a.Dest == b.Dest &&
		a.DPort == b.DPort && a.Comment == b.Comment
}

// sameLiveRule is sameRule plus the enable flag: a rule disabled by hand reads as missing, so the reconcile puts it back.
func sameLiveRule(a, b FirewallRule) bool { return sameRule(a, b) && a.Enable == b.Enable }

// ReconcileIsolation brings the cluster firewall to the isolation rule set: this portal's
// provider-wide DROPs (blocked = the management networks plus the operator's extra ones; sandbox =
// the sandbox cluster's networks, fenced in both directions) and this project's ACCEPTs over its
// subnets; allow are the sandbox endpoints (isolationRules). Idempotent; call after a vnet of the project is created or
// deleted, and from the sync job, which repairs drift and rolls a changed rule set out to projects
// made before it. PVE adds a rule on top, and every step fails closed: DROPs go in before anything
// is removed, and an ACCEPT that names a subnet the project no longer has goes before its replacement is added. One
// that names only subnets the project has goes after it, so no traffic waits for the rule in between. That holds while
// the provider-wide rules are current: when they change, rebuildIsolation puts the new DROPs above the ACCEPTs and
// brings those back on top last.
func (s *Service) ReconcileIsolation(ctx context.Context, projectID, pool string, blocked, sandbox []string, allow ...string) error {
	return s.reconcileIsolation(ctx, projectID, pool, blocked, sandbox, nil, allow...)
}

// ReconcileIsolationInventory is the sync path. The inventory was verified before
// taking the SDN lease: neither a stale row nor a filtered live list may change grants.
func (s *Service) ReconcileIsolationInventory(ctx context.Context, projectID, pool string, blocked, sandbox, cidrs []string, allow ...string) error {
	return s.reconcileIsolation(ctx, projectID, pool, blocked, sandbox, &cidrs, allow...)
}

func (s *Service) reconcileIsolation(ctx context.Context, projectID, pool string, blocked, sandbox []string, verifiedCIDRs *[]string, allow ...string) error {
	if err := s.reconcileDrops(ctx, false, pool, blocked, sandbox, allow); err != nil {
		return err
	}

	cidrs, err := s.projectCIDRs(ctx, projectID)
	if err != nil {
		return err
	}
	if verifiedCIDRs != nil && !slices.Equal(cidrs, slices.Sorted(slices.Values(*verifiedCIDRs))) {
		return errors.New("pve isolation: network inventory changed before reconciliation; retry after sync")
	}
	return s.setProjectIsolation(ctx, projectID, pool, cidrs)
}

// projectCIDRs are the subnets of the project's vnets, sorted. An answer without a list is an error and not a project
// without networks: its rules stay as they are.
func (s *Service) projectCIDRs(ctx context.Context, projectID string) ([]string, error) {
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return nil, err
	}
	if vnets == nil {
		return nil, errors.New("pve isolation: no SDN vnet list returned")
	}
	var cidrs []string
	for _, v := range vnets {
		if pid, _, ok := aliasProject(v.Alias); !ok || pid != projectID {
			continue
		}
		subs, err := s.C.ListSDNSubnets(ctx, v.Vnet)
		if err != nil {
			return nil, err
		}
		if subs == nil {
			return nil, fmt.Errorf("pve isolation: no subnet list returned for vnet %s", v.Vnet)
		}
		for _, sub := range subs {
			cidrs = append(cidrs, sub.CIDR)
		}
	}
	slices.Sort(cidrs)
	return cidrs, nil
}

// ErrIsolationRefused marks the cases in which ReconcileProviderIsolation writes nothing on purpose and the next cycle
// will not either: a config or a cluster state someone has to change, not a failed call.
var ErrIsolationRefused = errors.New("pve isolation")

func refused(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrIsolationRefused, fmt.Sprintf(format, a...))
}

// ReconcileProviderIsolation writes this portal's provider-wide DROPs and touches no project's ACCEPTs: the sync calls
// it once per provider that carries a managed-services installation (and for no other provider), so the rules exist
// before the first tenant network and the managed-services preflight can be made green on a provider with no project
// (on a cluster another portal shares, ErrIsolationPending never applies).
// It has no tenant waiting and none of its own to protect, so it refuses (ErrIsolationRefused) wherever a write could
// do harm: on a node read that is not complete, for a cidrPool that overlaps a management network ("DROP pool to pool"
// would only cut the nodes off each other), and when the rules in place are for another pool (otherPool), drop
// something its own set does not (uncovered) or accept other sandbox endpoints than its own (otherAccepts): a portal
// or provider that shares the rule owner may depend on them. It refuses as well while a project's rules for the pool
// are in place and the set is not its own (projectMaintained): that project's sync writes the set. It therefore only
// ever adds DROPs, to a set no project's sync maintains; a changed cidrPool, a narrowed list or changed sandbox
// endpoints are rolled out by the per-project path, or by hand.
func (s *Service) ReconcileProviderIsolation(ctx context.Context, pool string, blocked, sandbox []string, allow ...string) error {
	return s.reconcileDrops(ctx, true, pool, blocked, sandbox, allow)
}

// ErrIsolationNotInPlace: WriteProviderIsolation read the cluster firewall back and this portal's provider-wide rules
// are not the set it wanted (a node that did not report its networks keeps the DROPs in place as they are, or
// someone else changed the list in between). Nothing is wrong with the config: the caller tries again.
var ErrIsolationNotInPlace = errors.New("pve isolation: the provider-wide rules are not in place")

// WriteProviderIsolation brings this portal's provider-wide rules to this config with no project, in the form a
// project's sync and a network create have (reconcileDrops without the refusals of ReconcileProviderIsolation), and
// reads the cluster firewall back: nil only when it then holds exactly the set, each rule enabled. It is for the one
// caller that has just changed the config itself and must not leave the rules to "the next provider sync": a
// platform run that added or removed its sandbox range (lab, 2026-11-26: until that sync the installation's own Check
// failed and every run stopped at its first stage, the one that switches sandboxes off included; with the scheduler
// off, or on a site with no project, no sync ever came). The provider sync's refusals protect a set it did not
// write from a call nobody asked for; here an operator's apply asks, as a tenant's network create does.
// Idempotent: a set already in place is not touched and no request but reads is made. Rules of another owner are
// never rewritten or removed, a project's ACCEPTs stay above the DROPs (rebuildIsolation), and the rules land in
// the order of isolationRules whatever the order before. The caller holds the SDN apply lock, as the sync does.
func (s *Service) WriteProviderIsolation(ctx context.Context, pool string, blocked, sandbox []string, allow ...string) error {
	if err := s.reconcileDrops(ctx, false, pool, blocked, sandbox, allow); err != nil {
		return err
	}
	want, owner, _, _, complete, err := s.isolationWant(ctx, pool, blocked, sandbox, allow)
	if err != nil {
		return err
	}
	rules, err := s.C.ListClusterFirewallRules(ctx)
	if err != nil {
		return err
	}
	mine := slices.DeleteFunc(rules, func(r FirewallRule) bool { return r.Comment != owner })
	switch {
	case slices.EqualFunc(mine, want, sameLiveRule):
		return nil
	case !complete:
		return fmt.Errorf("%w: a PVE node did not report its networks, so the %s rules stay as they are until it does (%d in place, %d wanted)", ErrIsolationNotInPlace, owner, len(mine), len(want))
	}
	return fmt.Errorf("%w: %d %s rules read back, %d wanted", ErrIsolationNotInPlace, len(mine), owner, len(want))
}

// IsolationDiffersOnlyIn reports whether this portal's provider-wide rules in place differ from the set of this
// config in nothing but what names the networks own: with every rule from one of them left out (their DROPs and
// the ACCEPTs above them) and each of them taken off the other rules' destinations, the two sets are the same, in
// order and each rule enabled; where a long list is cut into several rules (splitRules) does not count. Then the tenant
// pool is fenced exactly as the config says, and the one thing missing or left over is the fence of a range the caller
// is about to write or take away itself. False with the datacenter firewall off or a node that did not report its
// networks. Read-only.
func (s *Service) IsolationDiffersOnlyIn(ctx context.Context, own []string, pool string, blocked, sandbox []string, allow ...string) (bool, error) {
	want, owner, _, _, complete, err := s.isolationWant(ctx, pool, blocked, sandbox, allow)
	if err != nil || !complete || len(own) == 0 {
		return false, err
	}
	// With the datacenter firewall off no rule is enforced, whatever the list says.
	if on, err := s.C.DatacenterFirewallEnabled(ctx); err != nil || !on {
		return false, err
	}
	rules, err := s.C.ListClusterFirewallRules(ctx)
	if err != nil {
		return false, err
	}
	without := func(list string) []string {
		return slices.DeleteFunc(strings.Split(list, ","), func(c string) bool { return slices.Contains(own, c) })
	}
	// One rule for each source and destination, sorted within rules that differ in nothing else.
	strip := func(in []FirewallRule) (out []FirewallRule) {
		first := 0
		for _, r := range in {
			dests := without(r.Dest)
			for _, src := range without(r.Source) {
				for _, dst := range dests {
					r.Source, r.Dest = src, dst
					if n := len(out); n > 0 {
						last := out[n-1]
						if last.Source, last.Dest = src, dst; !sameLiveRule(last, r) {
							first = n
						}
					}
					out = append(out, r)
				}
			}
			slices.SortFunc(out[min(first, len(out)):], func(a, b FirewallRule) int {
				return cmp.Or(cmp.Compare(a.Source, b.Source), cmp.Compare(a.Dest, b.Dest))
			})
		}
		return out
	}
	mine := slices.DeleteFunc(rules, func(r FirewallRule) bool { return r.Comment != owner })
	return slices.EqualFunc(strip(mine), strip(want), sameLiveRule), nil
}

// poolOverManagement is the error for a cidrPool that overlaps a management network of the nodes, which
// ReconcileProviderIsolation refuses to write rules for.
func poolOverManagement(pool *net.IPNet, mgmt []string) error {
	for _, m := range mgmt {
		if _, n, err := net.ParseCIDR(m); err == nil && (pool.Contains(n.IP) || n.Contains(pool.IP)) {
			return refused("cidrPool %s overlaps the management network %s: the provider sync writes no rule for it, choose another cidrPool", pool, n)
		}
	}
	return nil
}

// byHand is how rules no provider sync replaces are replaced on a provider with no project.
const byHand = "delete the %[1]s rules under Datacenter > Firewall and run a provider sync"

// otherPool is the error for owner rules in place that fence another pool than pool, nil otherwise: every rule set
// has "DROP pool to pool" (isolationRules), which names the pool it was written for.
func otherPool(mine []FirewallRule, owner string, pool *net.IPNet) error {
	for _, r := range mine {
		if r.Action == "DROP" && r.Source == r.Dest && r.Source != pool.String() {
			return refused("the %[1]s rules in the cluster firewall are for another pool (%[2]s), not cidrPool %[3]s: another portal or provider on this cluster uses the same pool prefix (give this provider its own poolPrefix), or this provider's cidrPool changed (a project's sync or a network create rewrites them; with no project, "+byHand+"); a provider sync with no project leaves them in place",
				owner, r.Source, pool)
		}
	}
	return nil
}

// uncovered is the error for an owner DROP in place that want would not keep: some source and destination it drops
// (each a network of its comma lists) lies in no DROP of want of the same type. Equal or wider networks cover.
func uncovered(mine, want []FirewallRule, owner string) error {
	// Older rules can name a single host without its /32 or /128.
	prefix := func(s string) (netip.Prefix, error) {
		if !strings.Contains(s, "/") {
			if ip, err := netip.ParseAddr(s); err == nil && ip.Zone() == "" {
				return netip.PrefixFrom(ip, ip.BitLen()), nil
			}
		}
		return netip.ParsePrefix(s)
	}
	covers := func(list, entry string) bool {
		e, eerr := prefix(entry)
		for _, c := range strings.Split(list, ",") {
			if p, err := prefix(c); c == entry || err == nil && eerr == nil && p.Bits() <= e.Bits() && p.Contains(e.Addr()) {
				return true
			}
		}
		return false
	}
	for _, r := range mine {
		if r.Action != "DROP" {
			continue
		}
		for _, src := range strings.Split(r.Source, ",") {
			for _, dst := range strings.Split(r.Dest, ",") {
				if !slices.ContainsFunc(want, func(w FirewallRule) bool {
					return w.Action == "DROP" && w.Type == r.Type && covers(w.Source, src) && covers(w.Dest, dst)
				}) {
					return refused("the %[1]s rules in the cluster firewall drop %[2]s to %[3]s, which this provider's cidrPool, blockedCidrs and sandboxCidrs do not: another portal or provider on this cluster uses the same pool prefix (give this provider its own poolPrefix), or this provider's list was narrowed (a project's sync or a network create rewrites them; with no project, "+byHand+"); a provider sync with no project removes no DROP in place",
						owner, src, dst)
				}
			}
		}
	}
	return nil
}

// otherAccepts is the error for owner ACCEPTs in place (the sandbox endpoints, isolationRules) that are not the ones of
// want. They sit above the sandbox DROPs, so replacing them would close an endpoint a portal or provider that shares
// the owner opened, or open one to its sandbox network that its own set drops.
func otherAccepts(mine, want []FirewallRule, owner string) error {
	if len(mine) == 0 {
		return nil
	}
	lacks := func(in []FirewallRule, r FirewallRule) bool {
		return r.Action == "ACCEPT" && !slices.ContainsFunc(in, func(x FirewallRule) bool { return sameRule(x, r) })
	}
	say := func(r FirewallRule, what string) error {
		return refused("the %[1]s rules in the cluster firewall %[2]s (%[3]s to %[4]s:%[5]s): another portal or provider on this cluster uses the same pool prefix (give this provider its own poolPrefix), or this provider's sandbox endpoints changed (a project's sync or a network create rewrites them; with no project, "+byHand+"); a provider sync with no project replaces no ACCEPT in place",
			owner, what, r.Source, r.Dest, r.DPort)
	}
	for _, r := range mine {
		if lacks(want, r) {
			return say(r, "have an ACCEPT for a sandbox endpoint that is not one of this provider's")
		}
	}
	for _, r := range want {
		if lacks(mine, r) {
			return say(r, "have no ACCEPT for this provider's sandbox endpoint")
		}
	}
	return nil
}

// projectMaintained is the error for owner rules in place that are not want while a project's ACCEPTs for this pool are
// in the firewall: that project's sync writes the provider-wide set on every cycle, whatever is in place. If it is a
// project of a portal or provider that shares the owner, a write here would be undone by it and done again, for ever,
// each time with the project's ACCEPTs deleted and added again; if it is this provider's, its sync has the write.
// ponytail: an ACCEPT does not say whose project it is. A sharer whose projects have no network yet is not seen (the
// two then rewrite in turn until its first network), and a project of another prefix on the same cidrPool is taken for
// a sharer; recording the set the provider-level call last wrote would tell them apart.
func projectMaintained(rules, mine, want []FirewallRule, owner string, pool *net.IPNet) error {
	if len(mine) == 0 || slices.EqualFunc(mine, want, sameLiveRule) ||
		!slices.ContainsFunc(rules, func(r FirewallRule) bool { return isProjectIsolationRule(r) && sourceInPool(r.Source, pool) }) {
		return nil
	}
	return refused("the %[1]s rules in the cluster firewall are not this provider's set (%[2]d in place, %[3]d wanted), and a project's rules for cidrPool %[4]s are in place, whose sync maintains them: a provider sync with no project replaces no such set. If the project is this provider's, its sync or a network create writes the set (run a provider sync). If not, another portal or provider on this cluster uses the same pool prefix (give this provider its own poolPrefix), or the same cidrPool under another prefix (then "+byHand+")",
		owner, len(mine), len(want), pool)
}

// providerRefusal is why the provider-level call leaves the owner rules in place (mine) as they are, nil when it may
// bring them to want.
func providerRefusal(rules, mine, want []FirewallRule, owner string, pool *net.IPNet) error {
	return cmp.Or(otherPool(mine, owner, pool), uncovered(mine, want, owner), otherAccepts(mine, want, owner),
		projectMaintained(rules, mine, want, owner, pool))
}

// reconcileDrops brings this portal's provider-wide rules (isolationWant) into the cluster firewall. providerLevel
// (the call with no project) refuses instead wherever ReconcileProviderIsolation says so.
func (s *Service) reconcileDrops(ctx context.Context, providerLevel bool, pool string, blocked, sandbox, allow []string) error {
	want, owner, poolNet, mgmt, complete, err := s.isolationWant(ctx, pool, blocked, sandbox, allow)
	if err != nil {
		return err
	}
	if providerLevel {
		// A node that did not answer may hold the management network the pool overlaps, and want lacks its DROP.
		if !complete {
			return refused("a PVE node did not report its networks; the provider sync writes no rule until it does")
		}
		if err := poolOverManagement(poolNet, mgmt); err != nil {
			return err
		}
	}
	rules, err := s.listedRules(ctx)
	if err != nil {
		return err
	}
	var mine []FirewallRule
	for _, r := range rules {
		if r.Comment == owner {
			mine = append(mine, r)
		}
	}
	if providerLevel {
		if err := providerRefusal(rules, mine, want, owner, poolNet); err != nil {
			return err
		}
	}
	// With a node down the list may miss a network only it knew, so DROPs in place stay until it is
	// back. A project's own ACCEPTs do not depend on it. A tenant's first network is not held up by a dead node.
	if !slices.EqualFunc(mine, want, sameLiveRule) && (complete || len(mine) == 0) {
		return s.rebuildIsolation(ctx, rules, want, owner, poolNet)
	}
	return nil
}

// isolationWant is this portal's provider-wide isolation rule set (isolationRules over the management networks plus
// blocked). complete is false when a node did not report its networks.
func (s *Service) isolationWant(ctx context.Context, pool string, blocked, sandbox, allow []string) (want []FirewallRule, owner string, poolNet *net.IPNet, mgmt []string, complete bool, err error) {
	if _, poolNet, err = net.ParseCIDR(pool); err != nil {
		return nil, "", nil, nil, false, fmt.Errorf("pve isolation: invalid cidrPool %q", pool)
	}
	if mgmt, complete, err = s.C.ManagementCIDRs(ctx); err != nil {
		return nil, "", nil, nil, false, err
	}
	allow = managementEndpoints(allow, append([]string{poolNet.String()}, blocked...))
	blocked = IsolationBlocked(mgmt, blocked)
	if sandbox, err = sandboxNets(poolNet, blocked, sandbox); err != nil {
		return nil, "", nil, nil, false, err
	}
	owner = s.isolationOwner()
	return isolationRules(poolNet.String(), blocked, sandbox, owner, allow...), owner, poolNet, mgmt, complete, nil
}

// CheckSandboxIsolation is the isolation release gate of a sandbox provider (docs/managed-sandbox.md §3): read-only,
// with the portal's token, it checks that the datacenter firewall is on and that this portal's isolation DROPs are in
// the cluster firewall, enabled, exactly as ReconcileIsolation writes them for these sandbox networks: the tenant pool
// may not reach them, and they reach neither the pool nor a blocked network.
func (s *Service) CheckSandboxIsolation(ctx context.Context, pool string, blocked, sandbox []string, allow ...string) error {
	if len(sandbox) == 0 {
		return errors.New("pve isolation: network.sandboxCidrs is empty, so no rule fences the sandbox network")
	}
	return s.checkIsolation(ctx, false, pool, blocked, sandbox, allow...)
}

// ErrIsolationPending: none of this portal's isolation rules is in the cluster firewall, and no tenant network
// exists on the cluster yet. Only the managed-services preflight gets it, so the provider has an installation: the next
// provider sync writes them (ReconcileProviderIsolation), the first tenant network does too before it goes live, and until then the sandbox gate (CheckSandboxIsolation) refuses every sandbox, so no
// tenant can reach anything.
var ErrIsolationPending = errors.New("pve isolation: no rule is written yet; a provider sync or the first tenant network writes them")

// CheckIsolation is CheckSandboxIsolation without its sandbox requirement (the managed-services preflight): read-only,
// it checks that the datacenter firewall is on and that this portal's isolation DROPs are in the cluster firewall,
// enabled, exactly as ReconcileIsolation writes them. With no rule of this portal and no tenant network on the whole
// cluster it answers ErrIsolationPending, with or without sandbox networks. A vnet alias does not say which portal
// made it, so another portal's tenant network ends the pending case too: the check then fails until a provider sync
// has written this portal's rules, which is the strict side of a question the cluster cannot answer.
func (s *Service) CheckIsolation(ctx context.Context, pool string, blocked, sandbox []string, allow ...string) error {
	return s.checkIsolation(ctx, true, pool, blocked, sandbox, allow...)
}

func (s *Service) checkIsolation(ctx context.Context, pendingOK bool, pool string, blocked, sandbox []string, allow ...string) error {
	want, owner, poolNet, mgmt, complete, err := s.isolationWant(ctx, pool, blocked, sandbox, allow)
	if err != nil {
		return err
	}
	if !complete {
		return errors.New("pve isolation: a PVE node did not report its networks, so the rule set cannot be checked")
	}
	on, err := s.C.DatacenterFirewallEnabled(ctx)
	if err != nil {
		return err
	}
	if !on {
		return errors.New("pve isolation: the datacenter firewall is off, so no isolation rule is enforced")
	}
	rules, err := s.listedRules(ctx)
	if err != nil {
		return fmt.Errorf("%w: rule list: %w", ErrFirewallRead, err)
	}
	var mine []FirewallRule
	for _, r := range rules {
		if r.Comment == owner {
			if r.Enable != 1 {
				return fmt.Errorf("pve isolation: rule %d (%s) is disabled", r.Pos, owner)
			}
			mine = append(mine, r)
		}
	}
	if slices.EqualFunc(mine, want, sameRule) {
		return nil
	}
	// The provider sync refuses in these cases (ReconcileProviderIsolation), so neither "pending" nor "a provider
	// sync writes them" would be true.
	if err := cmp.Or(poolOverManagement(poolNet, mgmt), providerRefusal(rules, mine, want, owner, poolNet)); err != nil {
		return err
	}
	if len(mine) == 0 && pendingOK {
		vnets, err := s.C.ListSDNVnets(ctx)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(vnets, func(v SDNVnet) bool { _, _, ok := aliasProject(v.Alias); return ok }) {
			return ErrIsolationPending
		}
	}
	what := "for sandbox networks " + strings.Join(sandbox, ",")
	if len(sandbox) == 0 {
		what = "for these blocked networks"
	}
	return fmt.Errorf("pve isolation: the %s rules in the cluster firewall are not the ones %s (%d in place, %d wanted); a provider sync writes them for a provider that has a project or a managed-services installation",
		owner, what, len(mine), len(want))
}

// sandboxNets normalises the sandbox networks. One that overlaps the tenant pool is refused: a
// tenant subnet inside it would be cut off from its own project, and the pool's DROPs would no
// longer say which side a packet came from. One that overlaps a blocked network (the management
// networks among them) is refused too: its DROPs would cut that network off the nodes' own
// addresses (PVE API, ssh, corosync).
func sandboxNets(pool *net.IPNet, blocked, cidrs []string) ([]string, error) {
	overlaps := func(a, b *net.IPNet) bool { return a.Contains(b.IP) || b.Contains(a.IP) }
	out := make([]string, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(strings.TrimSpace(c))
		if err != nil || n.IP.To4() == nil {
			return nil, fmt.Errorf("pve isolation: invalid sandboxCidrs entry %q (IPv4 CIDR)", c)
		}
		if overlaps(pool, n) {
			return nil, fmt.Errorf("pve isolation: sandboxCidrs entry %s overlaps cidrPool %s", n, pool)
		}
		for _, b := range blocked {
			if _, bn, err := net.ParseCIDR(b); err == nil && overlaps(bn, n) {
				return nil, fmt.Errorf("pve isolation: sandboxCidrs entry %s overlaps blocked network %s", n, b)
			}
		}
		out = append(out, n.String())
	}
	return slices.Compact(slices.Sorted(slices.Values(out))), nil
}

// rebuildIsolation replaces this portal's DROPs when they are missing or the networks changed.
// ACCEPTs inside the pool must stay above them, so they are re-added on top afterwards. Rules of
// another owner and ACCEPTs outside the pool are not touched: the new DROPs cannot shadow them. Neither is a disabled
// ACCEPT, which AddClusterFirewallRule would switch on: whether it is still wanted is for its project's pass to say.
// The same goes for an ACCEPT that a DROP of this portal already shadows, where a rebuild that was cut short leaves it:
// moving it would open what is closed now, so it stays below until setProjectIsolation puts it on top.
func (s *Service) rebuildIsolation(ctx context.Context, rules, want []FirewallRule, owner string, pool *net.IPNet) error {
	for i := len(want) - 1; i >= 0; i-- {
		if err := s.C.AddClusterFirewallRule(ctx, want[i]); err != nil {
			return err
		}
	}
	var accepts []FirewallRule
	for i := len(rules) - 1; i >= 0; i-- {
		r := rules[i]
		isAccept := isProjectIsolationRule(r) && r.Enable != 0 && sourceInPool(r.Source, pool) &&
			!slices.ContainsFunc(rules[:i], func(d FirewallRule) bool { return d.Comment == owner && shadows(d, r) })
		if r.Comment != owner && !isAccept {
			continue
		}
		if isAccept {
			accepts = append(accepts, r)
		}
		if err := s.deleteClusterRule(ctx, r); err != nil {
			return err
		}
	}
	for _, r := range accepts {
		if err := s.C.AddClusterFirewallRule(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// shadows reports whether the DROP d, placed above r, takes some of the traffic that r matches. An empty list is every
// address. Lists it cannot read count as the same networks.
func shadows(d, r FirewallRule) bool {
	meet := func(a, b string) bool {
		if a == "" || b == "" {
			return true
		}
		as, aerr := toCIDRs(strings.Split(a, ","))
		bs, berr := toCIDRs(strings.Split(b, ","))
		return aerr != nil || berr != nil || overlap(as, bs)
	}
	return d.Action == "DROP" && d.Enable != 0 && d.Type == r.Type && meet(d.Source, r.Source) && meet(d.Dest, r.Dest)
}

// deleteClusterRule removes the lowest rule equal to r. PVE addresses rules by position only, and
// another portal or an operator can edit the list at any moment, so the position is looked up
// fresh and sent with the list's digest: PVE refuses the delete if anything changed in between.
// The lowest match matters while a rebuild has the new copy of a rule on top. The enable flag is part of the
// match: deleting a rule disabled by hand must not take its enabled twin instead.
func (s *Service) deleteClusterRule(ctx context.Context, r FirewallRule) error {
	var err error
	for range 5 {
		rules, lerr := s.C.ListClusterFirewallRules(ctx)
		if lerr != nil {
			return lerr
		}
		if rules == nil {
			return errNoRuleList // says nothing about r
		}
		i := len(rules) - 1
		for i >= 0 && !sameLiveRule(rules[i], r) {
			i--
		}
		if i < 0 {
			return nil
		}
		if err = s.C.DeleteClusterFirewallRule(ctx, rules[i].Pos, rules[i].Digest); err == nil {
			return nil
		}
	}
	return err
}

func isProjectIsolationRule(r FirewallRule) bool {
	return strings.HasPrefix(r.Comment, isolationComment+":")
}

// sourceInPool reports whether a rule's source list names a network inside the pool. Any entry counts: a project that
// kept a network from a former cidrPool has subnets on both sides, in one rule.
func sourceInPool(source string, pool *net.IPNet) bool {
	return slices.ContainsFunc(strings.Split(source, ","), func(c string) bool {
		ip, _, err := net.ParseCIDR(c)
		return err == nil && pool.Contains(ip)
	})
}

// setProjectIsolation makes the project's rules match cidrs (none = no rules) and its connections with other networks
// (peerRules). An ACCEPT to replace that names a subnet outside cidrs is removed first; every other rule stays until the
// new ones are in place. An ACCEPT below a provider-wide DROP, where a rebuildIsolation that was cut short leaves it, has
// no effect: it is put on top again.
func (s *Service) setProjectIsolation(ctx context.Context, projectID, pool string, cidrs []string) error {
	rules, err := s.listedRules(ctx)
	if err != nil {
		return err
	}
	missing := append(projectIsolationRules(projectID, cidrs), retainedGatewayDrops(projectID, pool, cidrs)...)
	if len(cidrs) > 0 && s.Peers != nil {
		peers, err := s.peerRules(ctx, projectID)
		if err != nil {
			return err
		}
		missing = append(missing, peers...)
	}
	// Read removal intents after grants. If End raced the grant read, either the rule is still wanted by this pass
	// or the intent is visible here and the marker is written before the rule can be deleted.
	if s.MarkEndingPeerings != nil {
		if err := s.MarkEndingPeerings(ctx, projectID); err != nil {
			return err
		}
	}
	comment := isolationComment + ":" + projectID
	within := func(list string) bool {
		return !slices.ContainsFunc(strings.Split(list, ","), func(c string) bool { return !slices.Contains(cidrs, c) })
	}
	_, poolNet, poolErr := net.ParseCIDR(pool) // "" at a teardown
	dropsAbove := map[string]bool{}            // by rule type
	var replaced []FirewallRule
	for _, r := range rules {
		if r.Comment != comment {
			if r.Comment == s.isolationOwner() && r.Action == "DROP" && r.Enable != 0 {
				dropsAbove[r.Type] = true
			}
			continue
		}
		if i := slices.IndexFunc(missing, func(w FirewallRule) bool { return sameLiveRule(w, r) }); i >= 0 {
			if r.Action == "ACCEPT" && dropsAbove[r.Type] && poolErr == nil && sourceInPool(r.Source, poolNet) {
				replaced = append(replaced, r) // the lowest copy goes, after the new one is on top
				continue
			}
			missing = slices.Delete(missing, i, i+1)
			continue
		}
		if r.Action == "DROP" || within(r.Source) && within(r.Dest) {
			replaced = append(replaced, r)
			continue
		}
		if err := s.deleteClusterRule(ctx, r); err != nil {
			return err
		}
	}
	for _, r := range missing {
		if err := s.C.AddClusterFirewallRule(ctx, r); err != nil {
			return err
		}
	}
	for _, r := range replaced {
		if err := s.deleteClusterRule(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// applyWait bounds an apply: a task that hangs must not hold the sdn-apply lock for ever. A var for tests.
var applyWait = 10 * time.Minute

// ApplyAndWait commits pending SDN changes and waits for the apply task (ApplySDN says what its end does not prove).
// It refuses (*ApplyRefused) where BeforeApply does. Caller holds the platform sdn-apply lock.
func (s *Service) ApplyAndWait(ctx context.Context) error {
	if err := s.BeforeApply(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, applyWait)
	defer cancel()
	if s.Applying != nil {
		s.Applying(ctx)
	}
	upid, err := s.C.ApplySDN(ctx)
	if err != nil {
		return err
	}
	return s.C.WaitTask(ctx, upid)
}

// VnetStaticPool returns the address pool of a vnet whose zone has no DHCP (EVPN and VLAN zones, and a
// simple zone made without it): servers there get a fixed address over cloud-init,
// allocated by the platform. ok=false means the zone's own DHCP hands out addresses.
func (s *Service) VnetStaticPool(ctx context.Context, vnet string) (cidr, gateway, first, last string, ok bool, err error) {
	return s.VnetStaticPoolFor(ctx, vnet, "")
}

// vnetZone is the live zone of a vnet (the zero zone when Proxmox lists neither).
func (s *Service) vnetZone(ctx context.Context, vnet string) (SDNZone, error) {
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return SDNZone{}, err
	}
	zones, err := s.C.ListSDNZones(ctx)
	if err != nil {
		return SDNZone{}, err
	}
	for _, v := range vnets {
		if v.Vnet != vnet {
			continue
		}
		for _, z := range zones {
			if z.Zone == v.Zone {
				return z, nil
			}
		}
	}
	return SDNZone{}, nil
}

// VnetStaticPoolFor is VnetStaticPool on one subnet of the vnet: the one with this CIDR or holding
// this address ("" = the first).
func (s *Service) VnetStaticPoolFor(ctx context.Context, vnet, within string) (cidr, gateway, first, last string, ok bool, err error) {
	zone, err := s.vnetZone(ctx, vnet)
	if err != nil {
		return "", "", "", "", false, err
	}
	if zone.hasDHCP() {
		return "", "", "", "", false, nil
	}
	subs, err := s.C.ListSDNSubnets(ctx, vnet)
	if err != nil {
		return "", "", "", "", false, err
	}
	var sub SDNSubnet
	if within != "" {
		found := false
		for _, c := range subs {
			if SubnetHolds(c.CIDR, within) {
				sub, found = c, true
				break
			}
		}
		if !found {
			return "", "", "", "", false, conflictf("Network %s has no subnet %s", vnet, within)
		}
	} else if len(subs) == 0 {
		return "", "", "", "", false, fmt.Errorf("pve: vnet %s has no subnet", vnet)
	} else {
		sub = subs[0]
	}
	_, ipnet, err := net.ParseCIDR(sub.CIDR)
	if err != nil {
		return "", "", "", "", false, fmt.Errorf("pve: vnet %s subnet %q: %w", vnet, sub.CIDR, err)
	}
	first, last = staticHostRange(ipnet, sub.Gateway)
	if first == "" {
		return "", "", "", "", false, fmt.Errorf("pve: vnet %s subnet %q has no usable static IPv4 host range", vnet, sub.CIDR)
	}
	return sub.CIDR, sub.Gateway, first, last, true, nil
}

// VnetInUse reports whether any pool VM NIC sits on the vnet (delete guard).
func (s *Service) VnetInUse(ctx context.Context, projectID, vnetID string) (bool, error) {
	ids, err := s.VnetVMs(ctx, projectID, vnetID)
	return len(ids) > 0, err
}

// VnetVMs lists the pool VMs with a NIC on the vnet, by vmid as a row's ExternalID has it. It refuses when a VM of
// the project cannot be read: that one may sit on the vnet too.
func (s *Service) VnetVMs(ctx context.Context, projectID, vnetID string) ([]string, error) {
	vms, _, unread, err := s.poolVMs(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if len(unread) > 0 {
		return nil, errUnreadVMs()
	}
	ids := []string{}
	for _, vm := range vms {
		var cfg VMConfig
		gone, err := s.C.ReadListed(ctx, vm, func(vm ClusterResource) (err error) {
			cfg, err = s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
			return err
		})
		if err != nil {
			return nil, err
		}
		if gone {
			continue
		}
		for _, key := range nicKeys(cfg) {
			if nicBridge(cfg.Str(key)) == vnetID {
				ids = append(ids, strconv.Itoa(vm.VMID))
				break
			}
		}
	}
	return ids, nil
}

// --- NETWORK sync provider ---

type NetworkSyncProvider struct {
	svc       *Service
	region    string
	projectID string
}

func (s *Service) NetworkSyncProvider(region, projectID string) *NetworkSyncProvider {
	return &NetworkSyncProvider{svc: s, region: region, projectID: projectID}
}

func (p *NetworkSyncProvider) Type() string          { return cloud.TypeNetwork }
func (p *NetworkSyncProvider) ProjectID() string     { return p.projectID }
func (p *NetworkSyncProvider) CompareKeys() []string { return []string{} }

// List returns the project's vnets (ownership-alias filtered) with their subnet
// detail, shaped for the FE networks pages.
func (p *NetworkSyncProvider) List(ctx context.Context) ([]cloud.CloudResource, error) {
	vnets, err := p.svc.C.ListSDNVnets(ctx)
	if err != nil {
		return nil, networkInventoryError("", "cannot list vnets", err)
	}
	now := nowUTC()
	var out []cloud.CloudResource
	var zoneOf map[string]SDNZone // read once, at the project's first vnet
	for _, v := range vnets {
		pid, name, ok := aliasProject(v.Alias)
		if !ok || pid != p.projectID {
			continue
		}
		if zoneOf == nil {
			zones, err := p.svc.C.ListSDNZones(ctx)
			if err != nil {
				return nil, networkInventoryError("", "cannot list zones", err)
			}
			zoneOf = map[string]SDNZone{}
			for _, z := range zones {
				zoneOf[z.Zone] = z
			}
		}
		subs, err := p.svc.C.ListSDNSubnets(ctx, v.Vnet)
		if err != nil {
			return nil, networkInventoryError(v.Vnet, "cannot read subnets", err)
		}
		detail := SubnetDetail(subs, zoneOf[v.Zone])
		out = append(out, cloud.CloudResource{
			ExternalID: v.Vnet,
			ProjectID:  p.projectID,
			Region:     p.region,
			Type:       cloud.TypeNetwork,
			Data:       NetworkData(v.Vnet, vnetName(name), v.Zone, detail),
			Info:       &cloud.Info{UpdatedAt: &now},
		})
	}
	return out, nil
}

// MergeCached keeps the name of a network from before ValidNetworkName that its alias holds only the start of.
func (p *NetworkSyncProvider) MergeCached(cached, fresh map[string]any) {
	c, _ := cached["network"].(map[string]any)
	f, _ := fresh["network"].(map[string]any)
	name, _ := c["name"].(string)
	if f == nil || ValidNetworkName(p.projectID, name) {
		return
	}
	if _, kept, _ := aliasProject(VnetAlias(p.projectID, name)); f["name"] == vnetName(kept) {
		f["name"], fresh["networkName"] = name, name
	}
}

// NetworkDetail reads a vnet's subnets and its zone into the data.network sub-shape (SubnetDetail).
func (s *Service) NetworkDetail(ctx context.Context, vnet string) (map[string]any, error) {
	zone, err := s.vnetZone(ctx, vnet)
	if err != nil {
		return nil, err
	}
	subs, err := s.C.ListSDNSubnets(ctx, vnet)
	if err != nil {
		return nil, err
	}
	return SubnetDetail(subs, zone), nil
}

// SubnetDetail renders a vnet's subnets for data.network: the top-level cidr/gateway/snat/dhcp describe the first
// subnet, subnetDetails all of them. zone is the vnet's live zone, and it decides with the subnet. In a VLAN zone
// Proxmox does no SNAT, and in a zone without a DHCP server it hands out no address, whatever the subnet says (one
// written before CreateNetwork left the dhcp-range out there still carries it): the answer is false.
func SubnetDetail(subs []SDNSubnet, zone SDNZone) map[string]any {
	vlan := zone.Type == "vlan"
	staticPool := func(sub SDNSubnet) bool {
		if zone.Zone == "" || zone.hasDHCP() {
			return false
		}
		_, ipnet, _ := net.ParseCIDR(sub.CIDR)
		first, _ := staticHostRange(ipnet, sub.Gateway)
		return first != ""
	}
	// VnetStaticPoolFor defaults to the first subnet in Proxmox order, before the display sort.
	det := map[string]any{"staticPool": len(subs) > 0 && staticPool(subs[0])}
	slices.SortFunc(subs, func(a, b SDNSubnet) int { return cmp.Compare(a.CIDR, b.CIDR) })
	cidrs := make([]any, 0, len(subs))
	rows := make([]any, 0, len(subs))
	for i, sub := range subs {
		cidrs = append(cidrs, sub.CIDR)
		snat := !vlan && sub.SNAT == 1
		rows = append(rows, map[string]any{"cidr": sub.CIDR, "gateway": sub.Gateway, "snat": snat, "staticPool": staticPool(sub)})
		if i == 0 {
			det["cidr"], det["gateway"] = sub.CIDR, sub.Gateway
			det["snat"], det["dhcp"] = snat, zone.hasDHCP() && len(sub.DHCPRange) > 0
		}
	}
	det["subnets"], det["subnetDetails"] = cidrs, rows
	return det
}

// AddSubnet stages one more subnet on an owned vnet. On a vnet with DHCP it gets a range too, or
// its addresses would never be handed out. The caller holds the lock, reconciles isolation, applies.
func (s *Service) AddSubnet(ctx context.Context, projectID, vnet, cidr string, snat bool) (*SDNSubnet, error) {
	if err := s.ownedVnet(ctx, projectID, vnet); err != nil {
		return nil, err
	}
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, fmt.Errorf("pve network: bad cidr %q", cidr)
	}
	gw := firstHost(ipnet)
	o := SubnetOpts{CIDR: cidr, Gateway: gw, SNAT: snat}
	_, _, _, _, static, err := s.VnetStaticPool(ctx, vnet)
	if err != nil {
		return nil, err
	}
	if !static {
		o.DHCPStart, o.DHCPEnd = dhcpRange(ipnet, gw)
	}
	if err := s.C.CreateSDNSubnet(ctx, vnet, o); err != nil {
		return nil, err
	}
	return &SDNSubnet{CIDR: cidr, Gateway: gw}, nil
}

// RemoveSubnet stages the removal of a subnet of an owned vnet; a vnet keeps at least one.
func (s *Service) RemoveSubnet(ctx context.Context, projectID, vnet, cidr string) error {
	sub, count, err := s.ownedSubnet(ctx, projectID, vnet, cidr)
	if err != nil {
		return err
	}
	if count < 2 {
		return conflictf("A network keeps at least one subnet. Delete the network instead")
	}
	if err := s.revokeSubnetAccess(ctx, projectID, []SDNSubnet{*sub}); err != nil {
		return err
	}
	return s.C.DeleteSDNSubnet(ctx, vnet, sub.Subnet)
}

// A later holder can apply a staged deletion and reuse the CIDR, so the grants that name it go first. One rule names all
// subnets of the project: the rules of those that stay are added before, or a delete that is cut off here would leave
// the project's other networks without any until a sync can prove its servers. The rule of a connection with another
// network (peerRules) does not name the CIDR, a connected network is not deleted, and stays as it is.
func (s *Service) revokeSubnetAccess(ctx context.Context, projectID string, subs []SDNSubnet) error {
	rules, err := s.listedRules(ctx)
	if err != nil {
		return err
	}
	goes := func(cidr string) bool {
		return slices.ContainsFunc(subs, func(sub SDNSubnet) bool { return sub.CIDR == cidr })
	}
	var old []FirewallRule
	for _, r := range rules {
		if r.Comment == isolationComment+":"+projectID && r.Action == "ACCEPT" &&
			(slices.ContainsFunc(strings.Split(r.Source, ","), goes) || slices.ContainsFunc(strings.Split(r.Dest, ","), goes)) {
			old = append(old, r)
		}
	}
	if len(old) == 0 {
		return nil
	}
	cidrs, err := s.projectCIDRs(ctx, projectID)
	if err != nil {
		return err
	}
	for _, r := range projectIsolationRules(projectID, slices.DeleteFunc(cidrs, goes)) {
		if slices.ContainsFunc(rules, func(have FirewallRule) bool { return sameLiveRule(have, r) }) {
			continue
		}
		if err := s.C.AddClusterFirewallRule(ctx, r); err != nil {
			return err
		}
	}
	for _, r := range old {
		if err := s.deleteClusterRule(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// SetSubnetSNAT stages the outbound-internet switch of a subnet. Proxmox leaves the NAT rule of a subnet that is switched off
// or deleted on the nodes, and its API cannot remove it: installer/playbooks/files/proxcloud-snat-cleanup.py does, there.
func (s *Service) SetSubnetSNAT(ctx context.Context, projectID, vnet, cidr string, snat bool) error {
	sub, _, err := s.ownedSubnet(ctx, projectID, vnet, cidr)
	if err != nil {
		return err
	}
	return s.C.UpdateSDNSubnetSNAT(ctx, vnet, sub.Subnet, snat)
}

// SubnetSNATIs reports that a subnet's SNAT already is snat and nothing about it waits for an apply: a change that was
// staged and not applied (a failed apply) must still be applied. Proxmox names such a state only when asked for it.
func (s *Service) SubnetSNATIs(ctx context.Context, projectID, vnet, cidr string, snat bool) (bool, error) {
	if err := s.ownedVnet(ctx, projectID, vnet); err != nil {
		return false, err
	}
	var subs []SDNSubnet
	if err := s.C.get(ctx, "/cluster/sdn/vnets/"+url.PathEscape(vnet)+"/subnets", url.Values{"pending": {"1"}}, &subs); err != nil {
		return false, err
	}
	return slices.ContainsFunc(subs, func(sub SDNSubnet) bool {
		return sub.CIDR == cidr && sub.State == "" && (sub.SNAT == 1) == snat
	}), nil
}

func (s *Service) ownedVnet(ctx context.Context, projectID, vnet string) error {
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return err
	}
	for _, v := range vnets {
		if v.Vnet == vnet {
			if pid, _, ok := aliasProject(v.Alias); ok && pid == projectID {
				return nil
			}
			break
		}
	}
	return fmt.Errorf("pve network: vnet %s is not owned by project %s", vnet, projectID)
}

func (s *Service) ownedSubnet(ctx context.Context, projectID, vnet, cidr string) (*SDNSubnet, int, error) {
	if err := s.ownedVnet(ctx, projectID, vnet); err != nil {
		return nil, 0, err
	}
	subs, err := s.C.ListSDNSubnets(ctx, vnet)
	if err != nil {
		return nil, 0, err
	}
	for i := range subs {
		if subs[i].CIDR == cidr {
			return &subs[i], len(subs), nil
		}
	}
	return nil, 0, conflictf("Network %s has no subnet %s", vnet, cidr)
}

// SubnetHolds reports whether within (a CIDR or an address) is this subnet or inside it.
func SubnetHolds(cidr, within string) bool {
	if cidr == within {
		return true
	}
	_, n, err := net.ParseCIDR(cidr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(within)
	return ip != nil && n.Contains(ip)
}

// NetworkData builds the canonical data.network payload (create + sync share it).
func NetworkData(vnet, name, zone string, detail map[string]any) map[string]any {
	netMap := map[string]any{
		"id": vnet, "vnet": vnet, "name": name, "zone": zone,
		"status": "ACTIVE", "subnets": []any{},
	}
	for k, v := range detail {
		netMap[k] = v
	}
	if IsCustomerGatewayVNet(vnet) {
		netMap["gatewayMode"] = "customer"
	}
	return map[string]any{"networkName": name, "network": netMap}
}

// --- helpers ---

// firstHost is the .1 of a CIDR (the SDN gateway convention).
func firstHost(ipnet *net.IPNet) string {
	ip := ipnet.IP.To4()
	if ip == nil {
		return ""
	}
	out := make(net.IP, 4)
	copy(out, ip)
	out[3]++
	return out.String()
}

// staticHostRange is the platform-assigned IPv4 span, not a PVE DHCP range.
// Keep the first ten addresses reserved on /28 and larger subnets; smaller
// subnets use all hosts. Trim a gateway at either end; pickPublicIP skips one
// inside the span, along with addresses already allocated there.
func staticHostRange(ipnet *net.IPNet, gateway string) (string, string) {
	if ipnet == nil {
		return "", ""
	}
	ones, bits := ipnet.Mask.Size()
	if bits != 32 || ones > 30 {
		return "", "" // IPv4 network + broadcast must leave usable hosts
	}
	ip := ipnet.IP.Mask(ipnet.Mask).To4()
	if ip == nil {
		return "", ""
	}
	u32 := func(ip net.IP) uint32 {
		return uint32(ip[0])<<24 | uint32(ip[1])<<16 | uint32(ip[2])<<8 | uint32(ip[3])
	}
	base := u32(ip)
	first := base + 1
	if ones <= 28 {
		first = base + 10
	}
	last := (base | (^uint32(0) >> ones)) - 1
	if gw := net.ParseIP(gateway).To4(); gw != nil {
		n := u32(gw)
		if n == first {
			first++
		}
		if n == last {
			last--
		}
	}
	if first > last {
		return "", ""
	}
	addr := func(n uint32) string {
		return net.IPv4(byte(n>>24), byte(n>>16), byte(n>>8), byte(n)).String()
	}
	return addr(first), addr(last)
}

// dhcpRange keeps PVE's DHCP sizing policy: network+10 through the last host,
// only on /28 or larger IPv4 subnets. Static allocation has no such minimum.
func dhcpRange(ipnet *net.IPNet, gateway string) (string, string) {
	ip := ipnet.IP.To4()
	if ip == nil {
		return "", ""
	}
	ones, bits := ipnet.Mask.Size()
	size := 1 << (bits - ones)
	if size < 16 {
		return "", "" // too small for a sane pool
	}
	start := make(net.IP, 4)
	copy(start, ip)
	start[3] += 10
	last := make(net.IP, 4)
	copy(last, ip)
	n := uint32(ip[0])<<24 | uint32(ip[1])<<16 | uint32(ip[2])<<8 | uint32(ip[3])
	n += uint32(size) - 2 // last host
	last[0], last[1], last[2], last[3] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)
	return start.String(), last.String()
}

const base36 = "0123456789abcdefghijklmnopqrstuvwxyz"

func randBase36(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = base36[rand.Intn(len(base36))]
	}
	return string(b)
}

// SplitOwnershipAlias exposes the ownership-alias parse for tooling (drivers,
// operator scripts). ok=false for foreign/unmanaged vnets.
func SplitOwnershipAlias(alias string) (projectID, name string, ok bool) {
	return aliasProject(alias)
}
