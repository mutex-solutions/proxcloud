package externalservice

// proxmox.go — typed accessors for the "proxmox" provider kind
// (config.provider == "proxmox"; dbaas/ceph-s3 precedent). Document shape:
//
//	{
//	  "name": "Proxmox Lab", "type": "CLOUD", "status": "PUBLIC",
//	  "config": {
//	    "provider": "proxmox",
//	    "region":   "pve",                     // 1 cluster = 1 region; set once (clusters.go)
//	    "regions":  {"pve": {"displayName": "Homelab"}},
//	    "services": {"compute": {"pve": true}, "network": {"pve": true},
//	                 "volumev3": {"pve": true}, "image": {"pve": true}},
//	    "apiUrl":      "https://pve1.lab:8006",
//	    "apiUrls":     ["https://pve2.lab:8006"], // failover: other nodes or a VIP
//	    "caCert":      "-----BEGIN CERTIFICATE-----…", // cluster CA pin; takes precedence over fingerprint
//	    "tokenId":     "proxcloud@pve!platform", // full API token identity (secret half below)
//	    "fingerprint": "AA:BB:…",              // SHA-256 cert pin; empty → system CA
//	    "insecureTls": false,
//	    "poolPrefix":  "pc-",                  // PoolFor derivation — the tenancy boundary
//	    "guestDns": ["192.0.2.53"],           // optional for new static-IP servers and LB appliances, after template DNS
//	    "network": {                           // Phase 4
//	      "defaultZone": "overlay",
//	      "zones": {
//	        "overlay": {"kind": "evpn", "controller": "proxcloud", "asn": 65000,
//	                    "peers": ["10.0.0.1"], "exitNodes": ["pve1"], "mtu": 1450},
//	        "vlan":    {"kind": "vlan", "bridge": "vmbr0", "vlanMin": 100, "vlanMax": 199},
//	        "simple":  {"kind": "simple"}      // 1-node fallback; DHCP+SNAT need PVE ≥ 8.1. "dhcp": false makes
//	                                           // the zone without DHCP (tenant clusters, load balancers)
//	      },
//	      "publicNetworks": [{"id": "vmbr1", "name": "Internet",  // admin-designated inbound bridges, never
//	                          "cidr": "203.0.113.0/24",          // the management bridge; the IP pool
//	                          "gateway": "203.0.113.1",          // ProxCloud allocates public NICs from
//	                          "ranges": ["203.0.113.10-203.0.113.200"], // optional (default: whole cidr)
//	                          "exclude": ["203.0.113.53"]}],     // optional
//	      "cidrPool": "10.100.0.0/16",         // REQUIRED: every tenant CIDR lives inside it, never overlapping
//	      "isolation": "shared",               // "shared" (default zone + vnet DROP rules) | "evpn-per-project"
//	      "customerGateway": false,           // shared EVPN only; install the gateway rules on every node first
//	      "evpnController": "proxcloud",       // evpn-per-project: the controller every project zone uses
//	      "applyGuard": "on"                   // "off": apply SDN also where it removes a leg added to a node by
//	                                           // hand or activates an edit nobody applied (pve/applyguard.go)
//	    },
//	    "sandbox": {                           // the platform's sandbox workers, fenced by the sync (PVESandbox)
//	      "pool": "proxcloud-sandbox", "nodes": ["192.0.2.10-192.0.2.29"], "loadBalancers": ["192.0.2.200-192.0.2.209"],
//	      "dns": ["1.1.1.1"], "kubeletSources": ["198.51.100.0/24"], "snat": "203.0.113.50", "unsecuredMinAgeMinutes": 20,
//	      "proxy": {"address": "192.0.2.200", "port": 443,  // sandbox-proxy's MetalLB address, and the entry appliance
//	                "entry": {"vmid": 9110, "pool": "proxcloud-sandbox-entry", "address": "192.0.2.5"}}  // (its pool,
//	                                                                         // its address on the sandbox vnet)
//	      "registry": {"address": "198.51.100.226", "port": 443}  // the sandbox registry the workers pull from
//	      // written by a managed platform's run for its own sandbox machines, which sit on the platform network:
//	      // "platformInstallationId", "mode": "shared"|"separate", "bridge", "vlan", "deny": [...], "peers": [...],
//	      // "maxMachines": 6             (its sandbox group autoscales up to 6 machines; absent or 0: it does not)
//	    },                                     // + secret.sandboxKubeconfig (nodes get/list/patch)
//	    "storageProfiles": {                   // Phase 5 — honest capability flags
//	      "std": {"storages": {"*": "local-zfs"}, "shared": false, "snapshots": true,
//	              "thin": true, "liveMigrate": false, "replication": false}
//	    },                                     // validated on save: flags ≤ detected capabilities
//	    "capabilities": {                      // written by capability detection (services sync,
//	      "detectedAt": "2026-10-28T10:00:00Z",// admin re-detect, profile save) — never hand-edited
//	      "storages": {"local-zfs": {"type": "zfspool", "class": "performance", ...}}
//	    },
//	    "firewallEnforced": {                  // written by the services sync on every pass, never hand-edited:
//	      "ok": false, "reason": "the datacenter firewall is switched off ...", "at": "2026-11-30T10:00:00Z",
//	      "warning": "rule 2 of the security group ... names the IP set ..., which the cluster does not hold ..."
//	    },                                     // absent = no sync has read the site yet
//	    "networkChanges": {                    // written by the services sync too: whether an SDN apply is refused now
//	      "ok": false, "reason": "Proxmox reports \"error plat140\" on node pve1 ...", "at": "2026-12-22T10:00:00Z"
//	    },
//	    "networkApplied": {"since": "2026-12-24T10:00:00Z", "at": "2026-12-24T10:04:00Z"},  // the portal's last SDN
//	                                           // applies (PVENetworkApplied); written before each
//	    "tenantPath": {                        // written by the state sync after an apply (PVETenantPath)
//	      "ok": false, "nodes": ["pve1"], "reason": "after the network change of ...", "at": "2026-12-24T10:06:15Z"
//	    },
//	    "storageClasses": {                    // per storage: admin override + installer fio suggestion
//	      "nas-capacity": {"class": "capacity", "suggestedClass": "standard"}
//	    },
//	    "defaultStorageProfile": "std",
//	    "templates": {},                       // template catalog {slug: {vmid, node}}; a template on
//	                                           // shared storage clones to any node, a local one
//	                                           // only to its own node
//	    "storageHeadroomPct": 10,              // % of a storage kept free when placing disks
//	    "backupStorage": "nas-backup",         // shared store of server backups (NFS, CephFS, PBS); absent = none
//	    "importStorage": "nas-templates",      // store with import content for customer images; absent = no import
//	    "importUnknownSizeMaxGiB": 20,         // spool limit for a URL that states no size; absent = refuse such a URL
//	    "gpus": {},                            // Phase 6 — {mappingId: {"alias": "nvidia-4090"}}; with "kubernetes": true the
//	                                           // cards of the mapping go to Kubernetes nodes and to no server
//	    "nvidiaDriver": {"geforce": true,      // the image with the NVIDIA driver goes with GeForce cards too; absent = off
//	      "licence": {"by": "…", "at": "…"}},  // who confirmed NVIDIA's licence for the images the portal makes; written by the API only
//	    "overcommit": {"cpu": 4},              // scheduler capacity multiplier
//	    "reservedPlatformMemory": {"pve1": 16384}, // MiB per node the platform's own node groups may still grow into,
//	                                           // written by a platform run: kept free by every placement
//	    "metrics": {"source": "none"},         // until prometheus-pve-exporter is wired
//	    "provisioning": {"quota": {            // default project quota (PVEDefaultQuota), applied live to projects without their own
//	      "servers": 10, "vcpus": 20, "ramMb": 51200, "diskGb": 500,
//	      "networks": 5, "floatingIps": 2, "gpu": {"*": 0}}}
//	  },
//	  "secret": {"tokenSecret": "<uuid>"}      // encrypted at rest
//	}
//
// Tenancy model (ceph-s3 precedent): ONE admin token, the platform is the PDP. Every VM lives
// in the project's pool (PoolFor); every list filters by pool and every mutation re-verifies
// ownership against the platform's cached row — vnets, firewall groups and PCI mappings have no
// pool scoping in Proxmox, so the platform DB is the only tenancy boundary.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// IsProxmox reports whether this is a Proxmox VE provider (config.provider == "proxmox").
func (e *ExternalService) IsProxmox() bool { return e.Provider() == "proxmox" }

func (e *ExternalService) PVERegion() string { return e.providerRegion() }

// PVEPoolPrefix is the pool-prefix half of the PoolFor derivation (default "pc-").
func (e *ExternalService) PVEPoolPrefix() string {
	if p := str(e.Config["poolPrefix"]); p != "" {
		return p
	}
	return "pc-"
}

// PoolFor is the project's PVE pool id — the ONE place the derivation lives
// (RGWUIDFor precedent). Bootstrap persists the result on the service binding;
// teardown prefers the persisted value over re-deriving.
func (e *ExternalService) PoolFor(projectID string) string {
	return e.PVEPoolPrefix() + projectID
}

// PVEConfig assembles the pve.Config for pve.New from config + the decrypted secret.
func (e *ExternalService) PVEConfig() pve.Config {
	insecure, _ := e.Config["insecureTls"].(bool)
	return pve.Config{
		APIURL:               str(e.Config["apiUrl"]),
		APIURLs:              strList(e.Config["apiUrls"]),
		CACert:               str(e.Config["caCert"]),
		TokenID:              str(e.Config["tokenId"]),
		Secret:               str(e.secretMap()["tokenSecret"]),
		Fingerprint:          str(e.Config["fingerprint"]),
		InsecureTLS:          insecure,
		TimeoutSeconds:       intOf(e.Config["timeoutSeconds"]),
		SeedInventoryTokenID: e.PVEMetadataSettings().SeedInventoryTokenID,
		SeedInventorySecret:  str(e.secretMap()["seedInventoryTokenSecret"]),

		GuestDNS:               e.PVEGuestDNS(),
		ReservedPlatformMemory: reservedPlatformMemory(e.Config),
		ClosedNodes:            e.closedNodes,
	}
}

// PVEGuestDNS returns the validated guest DNS fallback. An invalid stored value (for example from an older API)
// does not opt in to writing a resolver.
func (e *ExternalService) PVEGuestDNS() []string {
	dns, _ := parsePVEGuestDNS(e.Config["guestDns"])
	return dns
}

// ValidatePVEGuestDNS checks the value a Proxmox provider save carries (nil or an empty list disables it).
func ValidatePVEGuestDNS(raw any) error {
	_, err := parsePVEGuestDNS(raw)
	return err
}

func parsePVEGuestDNS(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	const field = "config.guestDns"
	items, ok := raw.([]any)
	if !ok || len(items) > 3 {
		return nil, fmt.Errorf("%s must be an array of up to three IPv4 resolver addresses", field)
	}
	var out []string
	for i, item := range items {
		text, _ := item.(string)
		ip, err := netip.ParseAddr(text)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
			return nil, fmt.Errorf("%s[%d] must be a plain unicast IPv4 resolver address (not loopback or link-local)", field, i)
		}
		if slices.Contains(out, ip.String()) {
			return nil, fmt.Errorf("%s[%d] repeats an earlier resolver address", field, i)
		}
		out = append(out, ip.String())
	}
	return out, nil
}

// reservedPlatformMemory reads config.reservedPlatformMemory: node → MiB. A value that is not a number above 0 holds
// nothing.
func reservedPlatformMemory(cfg map[string]any) map[string]int64 {
	raw, _ := cfg["reservedPlatformMemory"].(map[string]any)
	var out map[string]int64
	for node, v := range raw {
		if n := intOf(v); n > 0 {
			if out == nil {
				out = map[string]int64{}
			}
			out[node] = int64(n)
		}
	}
	return out
}

// PVECSIGatewayConfig is PVEConfig with the CSI gateway's token (config.csiGatewayTokenId, secret.csiGatewaySecret)
// in place of the portal's. ok is false when the provider has none: the gateway then refuses its clusters.
func (e *ExternalService) PVECSIGatewayConfig() (cfg pve.Config, ok bool) {
	cfg = e.PVEConfig()
	cfg.TokenID, cfg.Secret = str(e.Config["csiGatewayTokenId"]), str(e.secretMap()["csiGatewaySecret"])
	return cfg, cfg.TokenID != "" && cfg.Secret != ""
}

// PVEBackupStorage is config.backupStorage: the shared store server backups go to ("" = no backups offered).
func (e *ExternalService) PVEBackupStorage() string { return str(e.Config["backupStorage"]) }

// PVEImportStorage is config.importStorage: the store with import content the portal streams customer images to
// ("" = no image import offered).
func (e *ExternalService) PVEImportStorage() string { return str(e.Config["importStorage"]) }

// PVEBootISOStorage is config.isoStorage: the one iso store a Kubernetes cluster's CAPMOX token sees, where its workers'
// bootstrap ISOs (kubeadm join tokens) land. Default `local`.
func (e *ExternalService) PVEBootISOStorage() string {
	if s := str(e.Config["isoStorage"]); s != "" {
		return s
	}
	return pve.DefaultBootISOStorage
}

// PVEImportUnknownSizeMaxGiB is config.importUnknownSizeMaxGiB: how large an image whose server states no size may get,
// spooled to the portal's temporary directory on the way. 0 (the default) refuses such a URL.
func (e *ExternalService) PVEImportUnknownSizeMaxGiB() int {
	if n, ok := e.Config["importUnknownSizeMaxGiB"].(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}

// PVEOvercommitCPU is the scheduler's CPU overcommit factor (default 4).
func (e *ExternalService) PVEOvercommitCPU() float64 {
	oc, _ := e.Config["overcommit"].(map[string]any)
	if f, ok := oc["cpu"].(float64); ok && f > 0 {
		return f
	}
	return 4
}

// PVEStorageHeadroomPct is config.storageHeadroomPct: the % of a storage's capacity the
// scheduler and volume creates keep free (default 10; 0 disables the headroom, not the check).
func (e *ExternalService) PVEStorageHeadroomPct() float64 {
	if f, ok := e.Config["storageHeadroomPct"].(float64); ok && f >= 0 && f < 100 {
		return f
	}
	return 10
}

// PVETemplate is one admin-curated OS template (config.templates entry).
type PVETemplate struct {
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	OSDistro  string `json:"osDistro,omitempty"`
	VMID      int    `json:"vmid"`
	Node      string `json:"node"`
	MinDiskGb int    `json:"minDiskGb,omitempty"`
	// Copies is a discovered template's per-node copy (node -> vmid). VMID/Node stay the primary.
	Copies map[string]int `json:"-"`
}

// OnNode returns the vmid to clone on node: the node's own copy, or 0 when it has none.
func (t PVETemplate) OnNode(node string) int {
	if id, ok := t.Copies[node]; ok {
		return id
	}
	if t.Node == node {
		return t.VMID
	}
	return 0
}

// PVEImageCatalog merges the templates discovered in the cluster with config.templates: an entry
// with vmid+node is an operator pin and wins; any other entry only overlays name, osDistro and
// minDiskGb on the discovered template of that slug. Sorted by slug.
func (e *ExternalService) PVEImageCatalog(found []pve.DiscoveredTemplate) []PVETemplate {
	pinned := map[string]bool{}
	out := e.PVETemplates()
	for _, t := range out {
		pinned[t.Slug] = true
	}
	overlay, _ := e.Config["templates"].(map[string]any)
	for _, d := range found {
		if pinned[d.Slug] {
			continue
		}
		distro, _, _ := strings.Cut(d.Slug, "-")
		t := PVETemplate{Slug: d.Slug, Name: d.Slug, OSDistro: distro, VMID: d.VMID, Node: d.Node, Copies: map[string]int{}}
		for node, c := range d.Copies {
			t.Copies[node] = c.VMID
			// The clone node is chosen after this minimum was checked and counted against the quota, and
			// a clone is never smaller than the copy it is made from: only the largest copy holds everywhere.
			t.MinDiskGb = max(t.MinDiskGb, c.DiskGb)
		}
		if o, ok := overlay[d.Slug].(map[string]any); ok {
			if v := str(o["name"]); v != "" {
				t.Name = v
			}
			if v := str(o["osDistro"]); v != "" {
				t.OSDistro = v
			}
			t.MinDiskGb = max(t.MinDiskGb, intOf(o["minDiskGb"])) // never less than what a clone gets
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

// PVEImages is PVEImageCatalog over the cluster's VM rows, for whoever shows or checks an image's minimum disk: a pin's
// minDiskGb may be left out or too low, and a clone is never smaller than the disk of the template it is made from.
func (e *ExternalService) PVEImages(rows []pve.ClusterResource) []PVETemplate {
	out := e.PVEImageCatalog(pve.DiscoverTemplates(rows))
	for i := range out {
		for _, r := range rows {
			if out[i].Copies == nil && r.Type == "qemu" && r.VMID == out[i].VMID && r.Node == out[i].Node {
				out[i].MinDiskGb = max(out[i].MinDiskGb, int((r.MaxDisk+1<<30-1)>>30))
			}
		}
	}
	return out
}

// PVETemplates reads the admin template catalog: config.templates =
// {"<slug>": {"vmid": 9000, "node": "pve1", "name": "Ubuntu 24.04", ...}}.
func (e *ExternalService) PVETemplates() []PVETemplate {
	m, _ := e.Config["templates"].(map[string]any)
	out := make([]PVETemplate, 0, len(m))
	for slug, raw := range m {
		t, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		tpl := PVETemplate{
			Slug:      slug,
			Name:      str(t["name"]),
			OSDistro:  str(t["osDistro"]),
			VMID:      intOf(t["vmid"]),
			Node:      str(t["node"]),
			MinDiskGb: intOf(t["minDiskGb"]),
		}
		if tpl.Name == "" {
			tpl.Name = slug
		}
		if tpl.VMID > 0 && tpl.Node != "" {
			out = append(out, tpl)
		}
	}
	return out
}

// PVENetwork is the admin network config (config.network).
type PVENetwork struct {
	DefaultZone       string
	Zones             map[string]pve.ZoneConfig
	CIDRPool          string
	BlockedCIDRs      []string // local and peer networks, on top of the nodes' management networks
	LocalBlockedCIDRs []string // blockedCidrs alone: operator entries and this installation's
	PeerCIDRs         []string // peerBlockedCidrs: other locations, never written into blockedCidrs
	// PlatformCIDRs are the entries of BlockedCIDRs a save of the provider's managed-services installation added
	// (config.network.platformBlockedCidrs): only these does a later save or a Remove take off again.
	PlatformCIDRs []string
	// SandboxCIDRs are the sandbox cluster's worker networks (config.network.sandboxCidrs): tenants may
	// not reach them, and they may reach neither tenants nor the blocked networks.
	SandboxCIDRs   []string
	PublicNetworks []PVEPublicNetwork
	// Isolation is pve.IsolationShared (default; anything unknown falls back to
	// it — still isolated) or pve.IsolationEVPN (a zone per project, templated
	// from DefaultZone, controller EVPNController).
	Isolation       string
	EVPNController  string
	CustomerGateway bool // Allow a customer's server to route a new network in the shared EVPN zone.
	// ApplyGuardOff is config.network.applyGuard "off": network changes are applied also where that removes a node's
	// hand-made leg or activates an edit that nobody applied (pve.Service.BeforeApply).
	ApplyGuardOff bool
	// Peering is config.network.peering: whether customers can connect networks here, and the node that ends the tunnels
	// to other locations.
	Peering PVEPeering
}

// PVEPeering is config.network.peering. Absent or malformed is off. Without a gateway only networks of this one
// location can be connected.
type PVEPeering struct {
	Enabled bool
	Gateway *PVEPeeringGateway
}

// PVEPeeringGateway is the node that ends the tunnels, with the IPv4 address and UDP port the other locations see.
// Draining: no new connection with another location.
type PVEPeeringGateway struct {
	Node     string `json:"node"`
	Address  string `json:"address"`
	Port     int    `json:"port"`
	Draining bool   `json:"draining"`
}

func pvePeering(v any) PVEPeering {
	m, _ := v.(map[string]any)
	out := PVEPeering{Enabled: boolean(m["enabled"])}
	if m["gateway"] == nil {
		return out
	}
	g, _ := m["gateway"].(map[string]any)
	draining, ok := g["draining"].(bool)
	port := intOf(g["port"]) // also of a text and of a fraction, which are no port
	_, text := g["port"].(string)
	f, isFloat := g["port"].(float64)
	gw := PVEPeeringGateway{Node: str(g["node"]), Address: str(g["address"]), Port: port, Draining: draining}
	addr, err := netip.ParseAddr(gw.Address)
	if gw.Node == "" || err != nil || !addr.Is4() || gw.Port < 1 || gw.Port > 65535 || text || isFloat && f != float64(port) || !ok && g["draining"] != nil {
		return PVEPeering{}
	}
	out.Gateway = &gw
	return out
}

// PVEMetadata is config.metadata: how servers get their NoCloud seed (pve/seed.go).
type PVEMetadata struct {
	// URL is the API's base URL as tenant vnets reach it ("" = the API's own base URL).
	URL string
	// ISOStorage holds seed CDs ("" = the first active iso storage on the VM's node, shared first).
	ISOStorage string
	// ForceISO seeds by CD even where a URL would work: tenants cannot reach the API at all.
	ForceISO bool
	// VendorData is the operator's vendor-data for every seeded server.
	VendorData string
	// SeedInventoryTokenID is a separately provisioned, global read-only token.
	// Its secret belongs in secret.seedInventoryTokenSecret, never config.
	SeedInventoryTokenID string
}

// PVEMetadataSettings reads config.metadata.
func (e *ExternalService) PVEMetadataSettings() PVEMetadata {
	m, _ := e.Config["metadata"].(map[string]any)
	force, _ := m["forceIso"].(bool)
	return PVEMetadata{URL: str(m["url"]), ISOStorage: str(m["isoStorage"]), ForceISO: force, VendorData: str(m["vendorData"]), SeedInventoryTokenID: str(m["seedInventoryTokenId"])}
}

// PVELoadBalancerImage is the image a load balancer's VM is cloned from (config.lbImage): a Debian
// family image with the guest agent and cloud-init.
func (e *ExternalService) PVELoadBalancerImage() string {
	if s := str(e.Config["lbImage"]); s != "" {
		return s
	}
	return "debian-13"
}

// PVEPublicNetwork is one admin-designated inbound bridge/vnet plus its IP pool:
// CIDR (+ Gateway), optionally narrowed to Ranges ("a-b" or a single address),
// minus Exclude. No CIDR = public NICs cannot attach there.
type PVEPublicNetwork struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	CIDR    string   `json:"cidr,omitempty"`
	Gateway string   `json:"gateway,omitempty"`
	Ranges  []string `json:"ranges,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// PVENetworkConfig reads config.network into its typed shape.
func (e *ExternalService) PVENetworkConfig() PVENetwork {
	n, _ := e.Config["network"].(map[string]any)
	out := PVENetwork{
		DefaultZone:       str(n["defaultZone"]),
		CIDRPool:          str(n["cidrPool"]),
		LocalBlockedCIDRs: strList(n["blockedCidrs"]),
		PeerCIDRs:         strList(n["peerBlockedCidrs"]),
		PlatformCIDRs:     strList(n["platformBlockedCidrs"]),
		SandboxCIDRs:      strList(n["sandboxCidrs"]),
		Zones:             map[string]pve.ZoneConfig{},
		Isolation:         pve.IsolationShared,
		EVPNController:    str(n["evpnController"]),
		CustomerGateway:   n["customerGateway"] == true,
		ApplyGuardOff:     str(n["applyGuard"]) == "off",
		Peering:           pvePeering(n["peering"]),
	}
	out.BlockedCIDRs = slices.Concat(out.LocalBlockedCIDRs, out.PeerCIDRs)
	// Firewall and import checks consume prefixes. Keep the original lists for edits and peer comparisons.
	for _, list := range [][]string{out.BlockedCIDRs, out.SandboxCIDRs} {
		for i, entry := range list {
			if ip, err := netip.ParseAddr(entry); err == nil {
				list[i] = netip.PrefixFrom(ip, ip.BitLen()).String()
			}
		}
	}
	if str(n["isolation"]) == pve.IsolationEVPN {
		out.Isolation = pve.IsolationEVPN
	}
	if zones, ok := n["zones"].(map[string]any); ok {
		for key, raw := range zones {
			z, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			out.Zones[key] = pve.ZoneConfig{
				Key:        key,
				Kind:       str(z["kind"]),
				Bridge:     str(z["bridge"]),
				VlanMin:    intOf(z["vlanMin"]),
				VlanMax:    intOf(z["vlanMax"]),
				Controller: str(z["controller"]),
				ASN:        intOf(z["asn"]),
				Peers:      strList(z["peers"]),
				ExitNodes:  strList(z["exitNodes"]),
				VRFVxlan:   intOf(z["vrfVxlan"]),
				MTU:        intOf(z["mtu"]),
				NoDHCP:     z["dhcp"] == false,
			}
		}
	}
	if pubs, ok := n["publicNetworks"].([]any); ok {
		for _, raw := range pubs {
			pn, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if id := str(pn["id"]); id != "" {
				name := str(pn["name"])
				if name == "" {
					name = id
				}
				out.PublicNetworks = append(out.PublicNetworks, PVEPublicNetwork{
					ID: id, Name: name, CIDR: str(pn["cidr"]), Gateway: str(pn["gateway"]),
					Ranges: strList(pn["ranges"]), Exclude: strList(pn["exclude"]),
				})
			}
		}
	}
	if out.DefaultZone == "" && len(out.Zones) == 1 {
		for k := range out.Zones {
			out.DefaultZone = k
		}
	}
	return out
}

// CheckHostProbe is shared by enrollment and the test itself. Enrollment holds the provider's network settings.
func (n PVENetwork) CheckHostProbe() error {
	if n.Isolation != pve.IsolationEVPN {
		return errors.New("the networks of this provider are not isolated with EVPN per project (config.network.isolation must be evpn-per-project)")
	}
	if z, ok := n.Zones[n.DefaultZone]; !ok || z.Type() != "evpn" || n.CIDRPool == "" {
		return errors.New("the provider has no default zone of type EVPN or no network pool (config.network.defaultZone, cidrPool)")
	}
	_, err := ParseCIDRPool(n.CIDRPool)
	return err
}

// ParseCIDRPool parses config.network.cidrPool, the range tenant networks are carved from: IPv4, /24 or larger.
func ParseCIDRPool(pool string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(pool)
	if err != nil || !p.Addr().Is4() || p.Bits() > 24 {
		return netip.Prefix{}, fmt.Errorf("cidrPool must be an IPv4 range of /24 or larger")
	}
	return p.Masked(), nil
}

// ValidatePVEIsolationCIDRs checks the raw lists before strList can discard a bad value.
// Compare the values themselves so an unchanged legacy problem can be reported without echoing the input.
func ValidatePVEIsolationCIDRs(raw, stored any) error {
	n, _ := raw.(map[string]any)
	old, _ := stored.(map[string]any)
	for _, key := range []string{"blockedCidrs", "sandboxCidrs", "peerBlockedCidrs"} {
		value, supplied := n[key]
		if prior, ok := old[key]; !supplied || ok && reflect.DeepEqual(prior, value) {
			continue
		}
		items := strList(value)
		list, array := value.([]any)
		_, typed := value.([]string)
		if !typed && (!array || len(items) != len(list)) {
			return fmt.Errorf("config.network.%s must be an array of IP addresses or CIDR strings", key)
		}
		for i, item := range items {
			item = strings.TrimSpace(item) // strList trims what it reads
			ip, err := netip.ParseAddr(item)
			if err != nil {
				prefix, _ := netip.ParsePrefix(item)
				ip = prefix.Addr()
			}
			if !ip.IsValid() || ip.Zone() != "" || ip.Is4In6() {
				return fmt.Errorf("config.network.%s[%d] must be an IP address or CIDR string", key, i)
			}
			if key == "sandboxCidrs" && !ip.Is4() {
				return fmt.Errorf("config.network.sandboxCidrs[%d] must be an IPv4 address or CIDR string", i)
			}
		}
	}
	return nil
}

// ValidatePVENetwork checks the config.network value a save carries (raw; nil is no network) against the block it
// replaces (stored; nil on a create). It refuses what is wrong and lets through what is missing: a provider is stored
// before its network is set up, and the setup checks of the connection test report what is still to do. A refused
// block is one whose tenant networks would fail: Proxmox takes an SDN zone id of at most 8 characters, a VLAN zone
// only on a bridge and a VLAN tag from 1 to 4094 (a vlan zone's vlanMin to vlanMax), the network code knows three
// kinds of zone, and a zone per project is copied from the default zone, which must then be EVPN
// (EnsureProjectZone). A problem the stored block already has is not refused again: the console sends the stored
// block back with every save, and a block from before this check may work (EnsureZone uses a zone that exists in
// Proxmox as it is), so it must not lock the provider.
func ValidatePVENetwork(raw, stored any) error {
	if err := ValidatePVEIsolationCIDRs(raw, stored); err != nil {
		return err
	}
	old := pveNetworkProblems(stored)
	for _, p := range pveNetworkProblems(raw) {
		if !slices.Contains(old, p) {
			return errors.New(p)
		}
	}
	return nil
}

// pveNetworkProblems lists every problem of a config.network value. A message names the value it refuses, so a
// changed wrong value is a new problem.
func pveNetworkProblems(raw any) (out []string) {
	if raw == nil {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return []string{"config.network must be an object"}
	}
	add := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	for _, k := range []string{"cidrPool", "defaultZone", "isolation"} {
		if _, isStr := m[k].(string); m[k] != nil && !isStr {
			add("config.network.%s must be a string", k)
		}
	}
	if g := m["applyGuard"]; g != nil && g != "on" && g != "off" {
		add("config.network.applyGuard must be on or off, not %v", g)
	}
	if pool := str(m["cidrPool"]); pool != "" {
		if _, err := ParseCIDRPool(pool); err != nil {
			add("config.network.%v, not %s", err, pool)
		}
	}
	zones, ok := m["zones"].(map[string]any)
	if !ok && m["zones"] != nil {
		add("config.network.zones must be an object")
	}
	for _, key := range sortedKeys(zones) {
		z, ok := zones[key].(map[string]any)
		if !ok {
			add("config.network.zones.%s must be an object", key)
			continue
		}
		if n := utf8.RuneCountInString(key); n == 0 || n > 8 {
			add("config.network.zones: the zone id %q is the Proxmox SDN zone id, of 1 to 8 characters", key)
		}
		kind, isStr := z["kind"].(string)
		if (z["kind"] != nil && !isStr) || !slices.Contains([]string{"", "evpn", "overlay", "vlan", "simple"}, kind) {
			add("config.network.zones.%s.kind must be evpn, vlan or simple, not %v", key, z["kind"])
		}
		if _, isBool := z["dhcp"].(bool); z["dhcp"] != nil && (!isBool || kind != "simple") {
			add("config.network.zones.%s.dhcp is for a simple zone and must be true or false (false: ProxCloud makes the zone without Proxmox's DHCP server), not %v", key, z["dhcp"])
		}
		if bridge, _ := z["bridge"].(string); kind == "vlan" && bridge == "" {
			add("config.network.zones.%s is a vlan zone and needs a bridge", key)
		}
		if kind == "vlan" {
			// The tags tenant vnets are given, read as PVENetworkConfig reads them (intOf: a JSON number, or the
			// string Ansible's "| int" sends); network.go counts from vlanMin to vlanMax.
			var tags [2]int
			before := len(out)
			for i, k := range []string{"vlanMin", "vlanMax"} {
				f, isFloat := z[k].(float64)
				tags[i] = intOf(z[k])
				if z[k] == nil {
					add("config.network.zones.%s is a vlan zone and needs %s (its networks get the VLAN tags vlanMin to vlanMax)", key, k)
				} else if tags[i] < 1 || tags[i] > 4094 || (isFloat && f != float64(tags[i])) {
					add("config.network.zones.%s.%s must be a VLAN tag, a whole number from 1 to 4094, not %v", key, k, z[k])
				}
			}
			if len(out) == before && tags[0] > tags[1] {
				add("config.network.zones.%s.vlanMin must be at most vlanMax, not %d with vlanMax %d", key, tags[0], tags[1])
			}
		}
	}
	n := (&ExternalService{Config: map[string]any{"network": m}}).PVENetworkConfig()
	def, ok := n.Zones[n.DefaultZone]
	if !ok && (n.DefaultZone != "" || len(zones) > 0) {
		add("config.network.defaultZone must name one of config.network.zones, not %q", n.DefaultZone)
	}
	if value, set := m["customerGateway"]; set && value != true && value != false {
		add("config.network.customerGateway must be true or false")
	}
	if n.CustomerGateway && (!ok || def.Type() != "evpn" || n.Isolation != pve.IsolationShared) {
		add("config.network.customerGateway requires an EVPN default zone with shared isolation")
	}
	if ok && n.Isolation == pve.IsolationEVPN && def.Type() != "evpn" {
		add("config.network.isolation evpn-per-project copies every project's zone from the default zone, which must then be an evpn zone; %s is %s", def.Key, def.Type())
	}
	return out
}

// PVESandbox is config.sandbox: the platform's sandbox workers, whose VM firewall the sync job applies and keeps
// (docs/managed-sandbox.md §2). The subnet is network.sandboxCidrs.
type PVESandbox struct {
	Pool           string
	Nodes          []string // worker addresses (ranges allowed)
	LoadBalancers  []string // the sandbox cluster's MetalLB addresses
	DNS            []string // resolvers the workers may ask (port 53 only)
	KubeletSources []string // who may reach a worker's kubelet
	SNAT           string   // the sandbox's own egress address (D14) on the exit node, or "node"; never reachable from a worker
	// UnsecuredMinAge: a new worker keeps the unsecured taint at least this long after it registers, past the
	// lifetime of the join token its own disk still holds (CABPK's default bootstrap token TTL is 15 minutes; the
	// default 20 leaves room for a token CABPK refreshed just before the Node registered).
	UnsecuredMinAge time.Duration
	Kubeconfig      string // secret.sandboxKubeconfig: the sandbox cluster, nodes get/list/patch
	Proxy           PVESandboxProxy
	Registry        PVESandboxRegistry
	// BuildStorage is config.sandbox.buildStorage: the template build bucket's endpoint as the workers reach it
	// (docs/managed-sandbox.md §7), the one more place outside the subnet build pods fetch from. Empty: no rule.
	BuildStorage PVESandboxRegistry
	// Portal is config.sandbox.portal: the portal API's address and port as sandbox-proxy reaches it to wake a paused
	// sandbox (docs/managed-sandbox.md §8), when it is a private address. Empty: no rule.
	Portal PVESandboxRegistry
	// What a managed platform's run writes for its own sandbox machines (docs/managed-services.md, Sandboxes), which
	// sit on the platform network and not on a vnet of their own. Owner is config.sandbox.platformInstallationId, the
	// installation the block belongs to ("" = the installer's). Mode is shared (a node group of the platform cluster)
	// or separate (the cluster pc-sandbox). Bridge and VLAN say where the machines' NIC is; Peers are the platform
	// cluster's own machines (shared only); Deny is what no sandbox machine reaches on top of what the sync reads from
	// the site: the platform network.
	Owner  string
	Mode   string
	Bridge string
	VLAN   int
	Peers  []string
	Deny   []string
	// MaxMachines is config.sandbox.maxMachines, written by a platform run whose sandbox group autoscales: the most
	// sandbox machines its autoscaler keeps. 0: they do not autoscale.
	MaxMachines int
	// ControlPlane is config.sandbox.controlPlane, "address:port": the API of the cluster the machines belong to, as
	// a platform run writes it for mode shared before the first machine exists (no kubeconfig names it yet). The
	// cluster isolation lets the sandbox range reach it and the peers (PVESandboxEndpoints). "" = not named.
	ControlPlane string
}

// PVESandboxRegistry is config.sandbox.registry: the sandbox registry's address and port (docs/managed-sandbox.md §6),
// the one place outside the sandbox subnet the workers pull images from. Empty Address: no registry rule.
type PVESandboxRegistry struct {
	Address string
	Port    int
}

// PVESandboxProxy is config.sandbox.proxy: sandbox-proxy's MetalLB address and port, and the platform HAProxy
// appliance in front of it (docs/managed-sandbox.md §4). The workers let only EntryAddress reach Address:Port; the sync
// keeps the appliance EntryVMID passing Port through to it. Empty Address: no public entry.
type PVESandboxProxy struct {
	Address      string
	Port         int
	EntryVMID    int
	EntryPool    string // the appliance's own pool: the sync touches the VM only there
	EntryAddress string // the appliance's address on the sandbox vnet
}

// PVESandboxConfig reads config.sandbox; ok is false when the provider has no sandbox pool.
func (e *ExternalService) PVESandboxConfig() (cfg PVESandbox, ok bool) {
	s, _ := e.Config["sandbox"].(map[string]any)
	cfg = PVESandbox{
		Pool: str(s["pool"]), Nodes: strList(s["nodes"]), LoadBalancers: strList(s["loadBalancers"]),
		DNS: strList(s["dns"]), KubeletSources: strList(s["kubeletSources"]), SNAT: str(s["snat"]),
		UnsecuredMinAge: 20 * time.Minute, Kubeconfig: str(e.secretMap()["sandboxKubeconfig"]),
		Owner: str(s["platformInstallationId"]), Mode: str(s["mode"]), Bridge: str(s["bridge"]), VLAN: intOf(s["vlan"]),
		Peers: strList(s["peers"]), Deny: strList(s["deny"]), ControlPlane: str(s["controlPlane"]), MaxMachines: intOf(s["maxMachines"]),
	}
	if m := intOf(s["unsecuredMinAgeMinutes"]); m > 0 {
		cfg.UnsecuredMinAge = time.Duration(m) * time.Minute
	}
	if p, _ := s["proxy"].(map[string]any); p != nil {
		e, _ := p["entry"].(map[string]any)
		cfg.Proxy = PVESandboxProxy{Address: str(p["address"]), Port: intOf(p["port"]), EntryVMID: intOf(e["vmid"]), EntryPool: str(e["pool"]), EntryAddress: str(e["address"])}
		if cfg.Proxy.Port == 0 {
			cfg.Proxy.Port = 443
		}
	}
	if r, _ := s["registry"].(map[string]any); r != nil {
		cfg.Registry = PVESandboxRegistry{Address: str(r["address"]), Port: intOf(r["port"])}
	}
	if b, _ := s["buildStorage"].(map[string]any); b != nil {
		cfg.BuildStorage = PVESandboxRegistry{Address: str(b["address"]), Port: intOf(b["port"])}
	}
	if p, _ := s["portal"].(map[string]any); p != nil {
		cfg.Portal = PVESandboxRegistry{Address: str(p["address"]), Port: intOf(p["port"])}
	}
	return cfg, cfg.Pool != ""
}

// PVESandboxEndpoints are the "address:port" places outside the sandbox subnet the workers' VM firewall opens
// (registry, build storage, portal; port 443 when unset). The cluster isolation lets the sandbox networks reach exactly
// these, above its DROPs, or one on a management network would stay unreachable (docs/managed-sandbox.md §2).
// With config.sandbox.controlPlane (a sandbox group of a platform cluster) the list also holds what such a machine
// opens toward its own cluster, as pve.SandboxClusterAllow writes it from the list the VM firewall is made from: the
// API address and the node range are blocked networks there, and the sandbox DROP would cut the machine off them.
// The registry of a managed platform (Owner) is not in the list: its address is one of the platform's load balancer
// range, which no blocked and no management network may overlap (platformlife.SiteProblems), so no DROP names it. Left
// out, the isolation rules of a site that runs stay as they are when its registry is built: a rewrite would take the
// DROPs away for a moment, and the isolation gate would refuse every sandbox for the minute that answer is kept.
func (e *ExternalService) PVESandboxEndpoints() []string {
	cfg, ok := e.PVESandboxConfig()
	if !ok {
		return nil
	}
	out := pve.SandboxClusterAllow(cfg.ControlPlane, cfg.Peers)
	for i, ep := range []PVESandboxRegistry{cfg.Registry, cfg.BuildStorage, cfg.Portal} {
		if ep.Address == "" || i == 0 && cfg.Owner != "" {
			continue
		}
		port := ep.Port
		if port == 0 {
			port = 443
		}
		out = append(out, net.JoinHostPort(ep.Address, strconv.Itoa(port)))
	}
	return out
}

// PVEStorageProfile is one admin-curated storage class (config.storageProfiles.<slug>):
// honest capability flags — the scheduler, FE badges, migration and billing all key
// off them; nothing silently falls back.
type PVEStorageProfile struct {
	Slug        string
	Label       string            // display name, e.g. "Capacity HDD (NFS)" ("" = the slug)
	Storages    map[string]string // node → storage id; "*" → same id on every node
	Shared      bool
	Snapshots   bool
	Thin        bool
	LiveMigrate bool
	Replication bool
	// Tier and Class are derived from the mapped storages (never configured on the profile):
	// Tier is full only when every storage is Ceph; Class is the lowest effective class of
	// its storages ("" while none was detected).
	Tier  string
	Class string
	// NoBootDisk / NoDBaaS are the profile's own bootDisk:false / dbaas:false downgrades.
	NoBootDisk bool
	NoDBaaS    bool
}

// Capacity reports whether the profile is HDD-class bulk storage (plan S18).
func (p PVEStorageProfile) Capacity() bool { return p.Class == pve.ClassCapacity }

// BootDisk reports whether a server's root disk may live on the profile: never on capacity class.
func (p PVEStorageProfile) BootDisk() bool { return !p.NoBootDisk && !p.Capacity() }

// DBaaS reports whether databases may use the profile: never on capacity class.
func (p PVEStorageProfile) DBaaS() bool { return !p.NoDBaaS && !p.Capacity() }

// DisplayName is the label, or the slug when none is set.
func (p PVEStorageProfile) DisplayName() string {
	if p.Label != "" {
		return p.Label
	}
	return p.Slug
}

// StorageFor resolves the profile's storage id on one node ("" = not available there).
func (p PVEStorageProfile) StorageFor(node string) string {
	if s, ok := p.Storages[node]; ok {
		return s
	}
	return p.Storages["*"]
}

// Placement returns the nodes the profile can place on right now — every node whose resolved
// storage (StorageFor) is currently active there, so "*" means the nodes where its storage is
// active, not every node — each with that storage's live state (the scheduler's free-space
// input). caps is pve.Client.DetectStorage's output.
func (p PVEStorageProfile) Placement(caps map[string]pve.StorageCapability) map[string]pve.StorageNodeState {
	out := map[string]pve.StorageNodeState{}
	for id, c := range caps {
		for node, st := range c.Nodes {
			if st.Active && p.StorageFor(node) == id {
				out[node] = st
			}
		}
	}
	return out
}

// classRank orders the storage classes; a profile's class is the lowest of its storages.
var classRank = map[string]int{pve.ClassCapacity: 1, pve.ClassStandard: 2, pve.ClassPerformance: 3}

// PVEStorageProfiles reads config.storageProfiles, deriving each profile's tier and class from
// config.capabilities and config.storageClasses.
func (e *ExternalService) PVEStorageProfiles() map[string]PVEStorageProfile {
	m, _ := e.Config["storageProfiles"].(map[string]any)
	out := map[string]PVEStorageProfile{}
	if len(m) == 0 {
		return out
	}
	detected := e.PVECapabilities().Storages
	overrides := e.PVEStorageClasses()
	classOf := func(id string) string {
		if c := overrides[id].Class; pve.ValidClass(c) {
			return c
		}
		return detected[id].Class
	}
	for slug, raw := range m {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		prof := PVEStorageProfile{Slug: slug, Label: str(p["label"]), Storages: map[string]string{}}
		if ss, ok := p["storages"].(map[string]any); ok {
			for node, id := range ss {
				if s := str(id); s != "" {
					prof.Storages[node] = s
				}
			}
		}
		prof.Shared, _ = p["shared"].(bool)
		prof.Snapshots, _ = p["snapshots"].(bool)
		prof.Thin, _ = p["thin"].(bool)
		prof.LiveMigrate, _ = p["liveMigrate"].(bool)
		prof.Replication, _ = p["replication"].(bool)
		full := len(prof.Storages) > 0
		for _, id := range prof.Storages {
			if c := classOf(id); c != "" && (prof.Class == "" || classRank[c] < classRank[prof.Class]) {
				prof.Class = c
			}
			if t := detected[id].Tier; t != pve.TierFull {
				full = false
			}
			// Downgrade-only, on every read: a claim the detected storage lacks is dropped, so a
			// profile written past ValidatePVEStorageProfiles (provider create, a storage that
			// lost a capability since) is never sold above what it can do.
			if len(detected) > 0 {
				c := detected[id]
				prof.Shared, prof.Snapshots, prof.Thin = prof.Shared && c.Shared, prof.Snapshots && c.Snapshots, prof.Thin && c.Thin
				prof.LiveMigrate, prof.Replication = prof.LiveMigrate && c.LiveMigrate, prof.Replication && c.Replication
			}
		}
		switch {
		case full:
			prof.Tier = pve.TierFull
		case len(detected) > 0:
			prof.Tier = pve.TierStandard
		}
		prof.NoBootDisk = p["bootDisk"] == false
		prof.NoDBaaS = p["dbaas"] == false
		// Snapshots on capacity class are not sold (NFS qcow2 internal snapshots block the VM).
		prof.Snapshots = prof.Snapshots && !prof.Capacity()
		if len(prof.Storages) > 0 {
			out[slug] = prof
		}
	}
	return out
}

// ValidatePVEStorageProfiles checks a config.storageProfiles value against the detected
// storage capabilities: every mapped storage exists, takes VM disks (content "images") and is
// active on its node ("*" = on at least one node), and a profile claims no capability flag its
// storages lack — admins may only downgrade. A capacity-class profile (its class comes from the
// storages' detected class or the storageClasses override) cannot claim snapshots, bootDisk or
// dbaas.
func ValidatePVEStorageProfiles(raw any, caps map[string]pve.StorageCapability, storageClasses any) error {
	if raw == nil {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("storageProfiles must be an object")
	}
	profiles := (&ExternalService{Config: map[string]any{
		"storageProfiles": m, "capabilities": PVECapabilities{Storages: caps}, "storageClasses": storageClasses,
	}}).PVEStorageProfiles()
	for _, slug := range sortedKeys(m) {
		p, ok := profiles[slug]
		if !ok {
			return fmt.Errorf("storage profile %q maps no storage", slug)
		}
		// pm holds the raw claims: PVEStorageProfiles already clamps parsed flags to detection.
		pm, _ := m[slug].(map[string]any)
		if p.Capacity() {
			for _, f := range []string{"snapshots", "bootDisk", "dbaas"} {
				if pm[f] == true {
					return fmt.Errorf("storage profile %q is capacity class (HDD) and cannot claim %s", slug, f)
				}
			}
		}
		for _, node := range sortedKeys(p.Storages) {
			id := p.Storages[node]
			c, ok := caps[id]
			switch {
			case !ok:
				return fmt.Errorf("storage profile %q: storage %q does not exist", slug, id)
			case !c.HasContent("images"):
				return fmt.Errorf("storage profile %q: storage %q does not allow VM disks (content images)", slug, id)
			case node == "*" && !anyActive(c):
				return fmt.Errorf("storage profile %q: storage %q is not active on any node", slug, id)
			case node != "*" && !c.Nodes[node].Active:
				return fmt.Errorf("storage profile %q: storage %q is not active on node %s", slug, id, node)
			}
			for _, f := range []struct {
				name string
				has  bool
			}{
				{"shared", c.Shared}, {"snapshots", c.Snapshots}, {"thin", c.Thin},
				{"liveMigrate", c.LiveMigrate}, {"replication", c.Replication},
			} {
				if pm[f.name] == true && !f.has {
					return fmt.Errorf("storage profile %q claims %s but storage %q (%s) does not support it", slug, f.name, id, c.Type)
				}
			}
		}
	}
	return nil
}

func anyActive(c pve.StorageCapability) bool {
	for _, n := range c.Nodes {
		if n.Active {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// PVECapabilities is config.capabilities: the last storage capability detection.
type PVECapabilities struct {
	DetectedAt time.Time                        `json:"detectedAt"`
	Storages   map[string]pve.StorageCapability `json:"storages"`
}

// PVECapabilities reads config.capabilities (zero value when never detected).
func (e *ExternalService) PVECapabilities() PVECapabilities {
	var out PVECapabilities
	if raw, ok := e.Config["capabilities"]; ok {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &out)
		}
	}
	return out
}

// PVEStorageClass is config.storageClasses.<storage>: the admin override (Class, wins) and
// the installer's fio suggestion (SuggestedClass, display-only — never applied on its own).
type PVEStorageClass struct {
	Class          string `json:"class,omitempty"`
	SuggestedClass string `json:"suggestedClass,omitempty"`
}

// PVEStorageClasses reads config.storageClasses.
func (e *ExternalService) PVEStorageClasses() map[string]PVEStorageClass {
	m, _ := e.Config["storageClasses"].(map[string]any)
	out := map[string]PVEStorageClass{}
	for id, raw := range m {
		if c, ok := raw.(map[string]any); ok {
			out[id] = PVEStorageClass{Class: str(c["class"]), SuggestedClass: str(c["suggestedClass"])}
		}
	}
	return out
}

// PVEVolumeProfileFunc resolves a disk's storage profile and storage class for the volume sync
// (billing attributes "profile" and "storage_class"): the VM's own profile when it maps that
// storage on the node, else the first profile (by slug) that does; the class is the storage's
// effective class.
func (e *ExternalService) PVEVolumeProfileFunc() pve.VolumeProfileFunc {
	profiles := e.PVEStorageProfiles()
	slugs := sortedKeys(profiles)
	detected := e.PVECapabilities().Storages
	overrides := e.PVEStorageClasses()
	return func(node, storage, vmProfile string) (string, string) {
		class := detected[storage].Class
		if c := overrides[storage].Class; pve.ValidClass(c) {
			class = c
		}
		if profiles[vmProfile].StorageFor(node) == storage && storage != "" {
			return vmProfile, class
		}
		for _, slug := range slugs {
			if profiles[slug].StorageFor(node) == storage && storage != "" {
				return slug, class
			}
		}
		return "", class
	}
}

// PVEProposedProfiles is pve.ProposeProfiles for caps (a fresh detection) under the provider's class overrides.
func (e *ExternalService) PVEProposedProfiles(caps map[string]pve.StorageCapability) map[string]any {
	classes := map[string]string{}
	for id, c := range e.PVEStorageClasses() {
		classes[id] = c.Class
	}
	return pve.ProposeProfiles(caps, classes)
}

// PVEEffectiveStorageClass is the class a storage is treated as: a valid admin override,
// else the detected class ("" when the storage was never detected).
func (e *ExternalService) PVEEffectiveStorageClass(storage string) string {
	if c := e.PVEStorageClasses()[storage].Class; pve.ValidClass(c) {
		return c
	}
	return e.PVECapabilities().Storages[storage].Class
}

// DetectPVECapabilities runs storage detection against the cluster and persists the result
// under config.capabilities (a partial update, so a concurrent admin edit of other config
// keys is not clobbered).
func (s *Service) DetectPVECapabilities(ctx context.Context, es *ExternalService, c *pve.Client) (PVECapabilities, error) {
	caps, err := c.DetectStorage(ctx)
	if err != nil {
		return PVECapabilities{}, err
	}
	out := PVECapabilities{DetectedAt: time.Now().UTC(), Storages: caps}
	if _, err := s.repo.col.SetByID(ctx, es.ID, map[string]any{"config.capabilities": out}, nil); err != nil {
		return PVECapabilities{}, err
	}
	return out, nil
}

// PVEFirewallEnforced is config.firewallEnforced: what the services sync last read about the site's firewall. OK false
// means Proxmox enforces no rule there, or not on every node, and Reason says why (it names nodes: an operator's text,
// not a tenant's). Warning, with OK true or false, names the product's rules that Proxmox skips because they name an IP
// set that is gone (operator text too). UnfinishedClones names the clones that were cut off and hold back the delete of
// their project's security groups, with the commands that remove them (pve.Service.UnfinishedClones). At is the time of
// that read. The sync is its only writer (SetPVEFirewallEnforced).
type PVEFirewallEnforced struct {
	OK               bool      `json:"ok"`
	Reason           string    `json:"reason,omitempty"`
	Warning          string    `json:"warning,omitempty"`
	UnfinishedClones string    `json:"unfinishedClones,omitempty"`
	At               time.Time `json:"at"`
}

// PVEFirewallEnforced reads config.firewallEnforced; known is false while no sync has read the site yet.
func (e *ExternalService) PVEFirewallEnforced() (state PVEFirewallEnforced, known bool) {
	raw, ok := e.Config["firewallEnforced"]
	if !ok {
		return state, false
	}
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, &state) != nil || state.At.IsZero() {
		return PVEFirewallEnforced{}, false
	}
	return state, true
}

// SetPVEFirewallEnforced stores config.firewallEnforced (a partial update, as DetectPVECapabilities).
func (s *Service) SetPVEFirewallEnforced(ctx context.Context, id string, state PVEFirewallEnforced) error {
	_, err := s.repo.col.SetByID(ctx, id, map[string]any{"config.firewallEnforced": state}, nil)
	return err
}

// PVENetworkChanges is config.networkChanges: whether the services sync last found that a network change would be
// refused (pve.Service.BeforeApply). OK false: tenants' network changes answer 409, and Reason says why and what to run
// (operator text, it names nodes). The sync is its only writer.
type PVENetworkChanges struct {
	OK     bool      `json:"ok"`
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

// PVENetworkChanges reads config.networkChanges; known is false while no sync has read the site yet.
func (e *ExternalService) PVENetworkChanges() (state PVENetworkChanges, known bool) {
	b, err := json.Marshal(e.Config["networkChanges"])
	known = err == nil && json.Unmarshal(b, &state) == nil && !state.At.IsZero()
	return state, known
}

// SetPVENetworkChanges stores config.networkChanges (a partial update, as DetectPVECapabilities).
func (s *Service) SetPVENetworkChanges(ctx context.Context, id string, state PVENetworkChanges) error {
	_, err := s.repo.col.SetByID(ctx, id, map[string]any{"config.networkChanges": state}, nil)
	return err
}

// PVENetworkWindow is how long after the start of a network apply a lost path can still show: the apply itself may take
// minutes, and a tenant cluster calls a worker's state unknown about 50 seconds after its last word.
const PVENetworkWindow = 10 * time.Minute

// PVENetworkApplied is config.networkApplied: At is when the portal last asked Proxmox to apply the network, Since the
// first one of the PVENetworkWindow before it, or the start of that window when applies go on for longer: the looks after
// those have said what was lost earlier. The zero value: none yet.
type PVENetworkApplied struct {
	Since time.Time `json:"since"`
	At    time.Time `json:"at"`
}

// PVENetworkApplied reads config.networkApplied.
func (e *ExternalService) PVENetworkApplied() (applied PVENetworkApplied) {
	e.leaf("networkApplied", &applied)
	return applied
}

// NotePVENetworkApply writes config.networkApplied for an apply that starts at. The caller holds the site's SDN lock.
func (s *Service) NotePVENetworkApply(ctx context.Context, id string, at time.Time) error {
	es, err := s.repo.FindByID(ctx, id)
	if err != nil || es == nil {
		return err
	}
	next := PVENetworkApplied{Since: at, At: at}
	if prev, from := es.PVENetworkApplied(), at.Add(-PVENetworkWindow); prev.At.After(from) {
		if next.Since = prev.Since; from.After(prev.Since) {
			next.Since = from
		}
	}
	_, err = s.repo.col.SetByID(ctx, id, map[string]any{"config.networkApplied": next}, nil)
	return err
}

// PVETenantPath is config.tenantPath: whether the workers of tenant clusters still reached their API servers after the
// portal's last network applies. Nodes are the Proxmox nodes on which none does (operator text, as Reason). The state
// sync is its only writer; the zero value while no apply was looked at.
type PVETenantPath struct {
	OK     bool      `json:"ok"`
	Nodes  []string  `json:"nodes,omitempty"`
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

// PVETenantPath reads config.tenantPath.
func (e *ExternalService) PVETenantPath() (state PVETenantPath) {
	e.leaf("tenantPath", &state)
	return state
}

// SetPVETenantPath stores config.tenantPath (a partial update, as DetectPVECapabilities).
func (s *Service) SetPVETenantPath(ctx context.Context, id string, state PVETenantPath) error {
	_, err := s.repo.col.SetByID(ctx, id, map[string]any{"config.tenantPath": state}, nil)
	return err
}

// leaf decodes one key of the config into out, which stays as it is when the key is absent or of another shape.
func (e *ExternalService) leaf(key string, out any) {
	if b, err := json.Marshal(e.Config[key]); err == nil {
		_ = json.Unmarshal(b, out)
	}
}

// SetPVECSIGatewayToken stores the CSI gateway's token of a Proxmox provider, the secret sealed: the two leaves alone,
// so a save of anything else on the row that runs at the same time loses neither. made is the configuration the token was
// made with. It goes to no other address, so a provider that has one by now is ErrAddressChanged.
func (s *Service) SetPVECSIGatewayToken(ctx context.Context, id string, made pve.Config) error {
	return s.repo.col.DB().WithTx(ctx, func(tc context.Context) error {
		var es ExternalService
		found, err := s.repo.col.GetForUpdate(tc, id, &es)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if known := made.Endpoints(); slices.ContainsFunc(es.PVEConfig().Endpoints(), func(u string) bool { return !slices.Contains(known, u) }) {
			return ErrAddressChanged
		}
		_, err = s.repo.col.SetByID(tc, id, map[string]any{"config.csiGatewayTokenId": made.TokenID, "secret.csiGatewaySecret": s.EncryptSecret(made.Secret)}, nil)
		return err
	})
}

// PVEDefaultStorageProfile is config.defaultStorageProfile (falls back to the
// single configured profile).
func (e *ExternalService) PVEDefaultStorageProfile() string {
	if s := str(e.Config["defaultStorageProfile"]); s != "" {
		return s
	}
	profiles := e.PVEStorageProfiles()
	if len(profiles) == 1 {
		for k := range profiles {
			return k
		}
	}
	return ""
}

// PVEBlockProfiles are the storage profiles whose stores may hold a VM's boot disk, which are the ones a managed
// Kubernetes cluster is offered as StorageClasses: the default profile first (it becomes the default class), then by
// slug, so without a usable default the first slug is it.
func (e *ExternalService) PVEBlockProfiles() []PVEStorageProfile {
	def := e.PVEDefaultStorageProfile()
	var out []PVEStorageProfile
	for _, p := range e.PVEStorageProfiles() {
		if p.BootDisk() {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b PVEStorageProfile) int {
		if (a.Slug == def) != (b.Slug == def) {
			if a.Slug == def {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Slug, b.Slug)
	})
	return out
}

// PVEGPUMappingsFor resolves EVERY cluster PCI mapping carrying a GPU alias whose cards go to servers, however the alias is
// spelled: this and those below compare and answer the normalized one (config.gpus = {"<mappingId>": {"alias":
// "nvidia-p40"}}). Several mappings may share one alias — the common "one mapping per card" operator shape — so this
// returns a set, sorted for deterministic scheduling. Empty = no server can get the alias.
func (e *ExternalService) PVEGPUMappingsFor(alias string) []string {
	var out []string
	for _, mappingID := range e.PVEGPUAliases()[cloud.NormalizeGPUAlias(alias)] {
		if e.PVEServerGPUAliasOf(mappingID) != "" {
			out = append(out, mappingID)
		}
	}
	return out
}

// PVENvidiaGeForce is config.nvidiaDriver.geforce: the operator offers the image with the NVIDIA driver for GeForce cards.
// NVIDIA licenses GeForce software for cards one owns and not for data centres, so only true turns it on.
func (e *ExternalService) PVENvidiaGeForce() bool {
	d, _ := e.Config["nvidiaDriver"].(map[string]any)
	on, _ := d["geforce"].(bool)
	return on
}

// PVENvidiaLicence is config.nvidiaDriver.licence: who confirmed, and when, that NVIDIA's licence applies to whoever runs
// this site. Without it the portal makes no image with the driver. A save of the provider keeps it.
type PVENvidiaLicence struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// PVENvidiaLicence reads config.nvidiaDriver.licence; accepted is false while nobody has confirmed it.
func (e *ExternalService) PVENvidiaLicence() (l PVENvidiaLicence, accepted bool) {
	var d struct {
		Licence PVENvidiaLicence `json:"licence"`
	}
	e.leaf("nvidiaDriver", &d)
	return d.Licence, !d.Licence.At.IsZero()
}

// PVENvidiaAnswers are the operator's two answers about the NVIDIA driver on a provider.
type PVENvidiaAnswers struct {
	Accepted bool // NVIDIA's licence applies to whoever runs this site (PVENvidiaLicence)
	GeForce  bool // PVENvidiaGeForce
}

func (e *ExternalService) nvidiaAnswers() PVENvidiaAnswers {
	_, accepted := e.PVENvidiaLicence()
	return PVENvidiaAnswers{Accepted: accepted, GeForce: e.PVENvidiaGeForce()}
}

// AnswerPVENvidiaDriver keeps the operator's answers in config.nvidiaDriver and leaves the rest of the row alone. acceptedBy is who
// says yes to the licence ("" = nobody does now): the first yes stays, with its time. geforce nil leaves the switch. The row is
// locked until the caller's transaction ends, so of two first answers one finds that of the other in before.
func (s *Service) AnswerPVENvidiaDriver(ctx context.Context, id, acceptedBy string, geforce *bool) (before, now PVENvidiaAnswers, err error) {
	err = s.repo.col.DB().WithTx(ctx, func(tc context.Context) error {
		var es ExternalService
		found, err := s.repo.col.GetForUpdate(tc, id, &es)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		before = es.nvidiaAnswers()
		now = before
		d, _ := es.Config["nvidiaDriver"].(map[string]any)
		next := map[string]any{}
		maps.Copy(next, d)
		if acceptedBy != "" && !before.Accepted {
			next["licence"], now.Accepted = PVENvidiaLicence{By: acceptedBy, At: time.Now().UTC()}, true
		}
		if geforce != nil && *geforce != before.GeForce {
			next["geforce"], now.GeForce = *geforce, *geforce
		}
		if now == before {
			return nil
		}
		_, err = s.repo.col.SetByID(tc, id, map[string]any{"config.nvidiaDriver": next}, nil)
		return err
	})
	return before, now, err
}

// NvidiaDriverErr refuses a config.nvidiaDriver whose switch for GeForce cards is neither on nor off: "true" in quotes counts as off.
func NvidiaDriverErr(cfg map[string]any) error {
	d, isBlock := cfg["nvidiaDriver"].(map[string]any)
	if _, set := d["geforce"].(bool); cfg["nvidiaDriver"] == nil || isBlock && (set || d["geforce"] == nil) {
		return nil
	}
	return errors.New(`config.nvidiaDriver must be {"geforce": true} or {"geforce": false}, without quotes around the value`)
}

// PVEGPUAliasOf names the GPU model of a PCI mapping ("" = the mapping is not a GPU), of either kind: what a machine has is
// billed and counted in the quota whichever way it got it. Which cards there are to hand out is a question to the two below.
func (e *ExternalService) PVEGPUAliasOf(mappingID string) string {
	m, _ := e.Config["gpus"].(map[string]any)
	g, _ := m[mappingID].(map[string]any)
	return cloud.NormalizeGPUAlias(str(g["alias"]))
}

// PVEServerGPUAliasOf is PVEGPUAliasOf for the mappings whose cards go to servers, "" for every other.
func (e *ExternalService) PVEServerGPUAliasOf(mappingID string) string {
	if e.PVEKubernetesGPUAliasOf(mappingID) != "" {
		return ""
	}
	return e.PVEGPUAliasOf(mappingID)
}

// PVEKubernetesGPUAliasOf is PVEGPUAliasOf for the mappings whose cards go to Kubernetes nodes, "" for every other:
// {"k8s-nvidia-3090": {"alias": "nvidia-3090", "kubernetes": true}}.
func (e *ExternalService) PVEKubernetesGPUAliasOf(mappingID string) string {
	m, _ := e.Config["gpus"].(map[string]any)
	g, _ := m[mappingID].(map[string]any)
	if marked, _ := g["kubernetes"].(bool); !marked {
		return ""
	}
	return e.PVEGPUAliasOf(mappingID)
}

// PVEGPUFor says what gets cards of a GPU model on this provider: "server", "kubernetes" (the nodes of node groups), both or none.
// A model whose alias does not begin with nvidia- goes to no node: a node group with it is refused (kamajiSettleGPUs).
func (e *ExternalService) PVEGPUFor(alias string) []string {
	out := []string{}
	if len(e.PVEGPUMappingsFor(alias)) > 0 {
		out = append(out, "server")
	}
	model := cloud.NormalizeGPUAlias(alias)
	if strings.HasPrefix(model, "nvidia-") && slices.ContainsFunc(e.PVEGPUAliases()[model], func(id string) bool { return e.PVEKubernetesGPUAliasOf(id) != "" }) {
		out = append(out, "kubernetes")
	}
	return out
}

// PVEHasKubernetesGPUs reports a provider with a mapping whose cards go to Kubernetes nodes.
func (e *ExternalService) PVEHasKubernetesGPUs() bool {
	m, _ := e.Config["gpus"].(map[string]any)
	for id := range m {
		if e.PVEKubernetesGPUAliasOf(id) != "" {
			return true
		}
	}
	return false
}

// PVEGPUMarksNotRead are the mappings whose "kubernetes" is neither true nor false ("true" in quotes, 1): it counts for
// nothing, and their cards go to servers.
func (e *ExternalService) PVEGPUMarksNotRead() []string {
	m, _ := e.Config["gpus"].(map[string]any)
	var out []string
	for id, raw := range m {
		g, _ := raw.(map[string]any)
		if mark := g["kubernetes"]; mark != nil {
			if _, read := mark.(bool); !read {
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// PVEGPUAliases lists the distinct GPU aliases the provider offers, each with its
// mapping ids of either kind (the capacity reads and the default price rules walk this).
func (e *ExternalService) PVEGPUAliases() map[string][]string {
	m, _ := e.Config["gpus"].(map[string]any)
	out := map[string][]string{}
	for mappingID, raw := range m {
		g, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if alias := cloud.NormalizeGPUAlias(str(g["alias"])); alias != "" {
			out[alias] = append(out[alias], mappingID)
		}
	}
	for a := range out {
		sort.Strings(out[a])
	}
	return out
}

// PVEQuotaKeys are the resource quota keys the Proxmox create paths enforce (Project.Quota,
// plus the "gpu" {model|"*": n} map). Absent key = unlimited.
var PVEQuotaKeys = []string{"servers", "vcpus", "ramMb", "diskGb", "networks", "floatingIps"}

// SecurityGroupQuotaKeys limit what a project may write into the firewall file every tenant's rules are read from: its
// own security groups, and the rules in them. They share the quota document with PVEQuotaKeys but are resolved key by
// key (SecurityGroupLimit) and are never unlimited.
var SecurityGroupQuotaKeys = []string{"securityGroups", "securityGroupRules"}

// securityGroupLimitDefaults are the limits of a project and provider that set none. The release's spike on the
// firewall file's size decides whether these numbers stay.
var securityGroupLimitDefaults = map[string]int{"securityGroups": 10, "securityGroupRules": 100}

// SecurityGroupLimit resolves one of SecurityGroupQuotaKeys: the project's own value, else the provider default's
// (config.provisioning.quota), else the built-in one. An absent, negative or non-numeric value falls through: unlike
// the other Proxmox keys there is no unlimited.
func (e *ExternalService) SecurityGroupLimit(projectQuota map[string]any, key string) int {
	prov, _ := e.Config["provisioning"].(map[string]any)
	def, _ := prov["quota"].(map[string]any)
	for _, q := range []map[string]any{projectQuota, def} {
		if n, ok := intFrom(q[key]); ok && n >= 0 {
			return n
		}
	}
	return securityGroupLimitDefaults[key]
}

// pveQuotaAliases maps the legacy alias keys (instances/cores/ram/gigabytes/floatingips) the
// generic provider quota editor (and the set_provider_default_quota MCP tool) still write onto
// the Proxmox keys. ram is MB in both.
var pveQuotaAliases = map[string]string{
	"instances": "servers", "cores": "vcpus", "ram": "ramMb", "gigabytes": "diskGb", "floatingips": "floatingIps",
}

// DefaultQuotaNotWhole names the first limit of a default quota that is not a whole number (1.5, "5"), "" when there
// is none: PVEDefaultQuota and SecurityGroupLimit would cut it or pass it by without a word. Keys they do not read are
// not checked, and a negative number stays "unlimited".
func DefaultQuotaNotWhole(q map[string]any) string {
	whole := func(v any) bool {
		f, ok := v.(float64)
		return v == nil || ok && f == math.Trunc(f) && math.Abs(f) <= 1<<53
	}
	for _, key := range slices.Concat(PVEQuotaKeys, SecurityGroupQuotaKeys, slices.Sorted(maps.Keys(pveQuotaAliases))) {
		if !whole(q[key]) {
			return key
		}
	}
	gpu, _ := q["gpu"].(map[string]any)
	for _, model := range slices.Sorted(maps.Keys(gpu)) {
		if !whole(gpu[model]) {
			return "gpu." + model
		}
	}
	return ""
}

// PVEDefaultQuota is the provider's default project quota (config.provisioning.quota) in
// Project.Quota keys, or nil when none is set. A Proxmox key wins over its legacy alias;
// negative values (e.g. -1) mean unlimited and are dropped, as are non-numbers and keys
// Proxmox does not enforce (volumes, ports, …). "gpu" is copied as-is.
func (e *ExternalService) PVEDefaultQuota() map[string]any {
	prov, _ := e.Config["provisioning"].(map[string]any)
	q, _ := prov["quota"].(map[string]any)
	out := map[string]any{}
	for alias, key := range pveQuotaAliases {
		if n, ok := intFrom(q[alias]); ok && n >= 0 {
			out[key] = n
		}
	}
	for _, key := range PVEQuotaKeys {
		if n, ok := intFrom(q[key]); ok && n >= 0 {
			out[key] = n
		}
	}
	if gpu, ok := q["gpu"].(map[string]any); ok && len(gpu) > 0 {
		out["gpu"] = gpu
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MergePVEDefaultQuota fills the keys of defaults that the stored default quota (config.provisioning.quota) does not
// set, and returns the result with the keys it added (sorted). What is stored always wins: a key set under its legacy
// alias, or set to a negative value (unlimited), counts as set, and every other stored key (the per-model "gpu" limits,
// the sandbox keys) is kept as it is.
func MergePVEDefaultQuota(stored map[string]any, defaults map[string]int) (map[string]any, []string) {
	out := maps.Clone(stored)
	if out == nil {
		out = map[string]any{}
	}
	set := func(key string) bool {
		if _, ok := stored[key]; ok {
			return true
		}
		for alias, k := range pveQuotaAliases {
			if _, ok := stored[alias]; ok && k == key {
				return true
			}
		}
		return false
	}
	var added []string
	for _, key := range sortedKeys(defaults) {
		if !set(key) {
			out[key] = defaults[key]
			added = append(added, key)
		}
	}
	return out, added
}
