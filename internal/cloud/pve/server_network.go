package pve

import (
	"cmp"
	"context"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
)

func shouldReadServerAgent(r ClusterResource) bool {
	return r.Status == "running" && LBOfTags(r.Tags) == "" && (MediaServerID(r.Tags) == "" || HasTag(r.Tags, mediaAgentTag))
}

func (s *Service) observedServerData(ctx context.Context, r ClusterResource, cfg VMConfig, ifaces []AgentInterface, gpu map[string]any, bridgeMTUs func() map[string]int) map[string]any {
	fromISO := MediaServerID(r.Tags) != ""
	data := ServerData(r, serverAddresses(cfg, ifaces, fromISO), gpu)
	if fromISO && len(nicKeys(cfg)) > 0 {
		data["server"].(map[string]any)["guestInstallNetwork"] = s.installNetworkSettings(ctx, r.Node, cfg, bridgeMTUs())
	}
	return data
}

func serverAddresses(cfg VMConfig, ifaces []AgentInterface, fromISO bool) map[string]any {
	public := map[string]bool{}
	reserved := map[string]string{}
	slotByMAC := map[string]string{}
	keys := nicKeys(cfg)
	for _, slot := range keys {
		if addr := ipconfigAddr(cfg.Str("ipconfig" + slot[3:])); addr != "" {
			reserved[slot] = addr
			public[addr] = slot != "net0"
		}
		if fromISO {
			if mac, err := net.ParseMAC(nicMAC(cfg.Str(slot))); err == nil {
				key := mac.String()
				if _, duplicate := slotByMAC[key]; duplicate {
					slotByMAC[key] = ""
				} else {
					slotByMAC[key] = slot
				}
			}
		}
	}
	out := map[string]any{}
	seen := map[string]bool{}
	add := func(row map[string]any, isPublic bool, source string) {
		group := "private"
		if isPublic {
			group = "public"
		}
		if fromISO {
			row["source"] = source
		}
		list, _ := out[group].([]any)
		out[group] = append(list, row)
	}
	for i, iface := range ifaces {
		var slot string
		if fromISO {
			if mac, err := net.ParseMAC(iface.HardwareMAC); err == nil {
				slot = slotByMAC[mac.String()]
			}
		}
		entries, _ := AgentAddresses(ifaces[i : i+1])["private"].([]any)
		for _, entry := range entries {
			row := entry.(map[string]any)
			addr := row["addr"].(string)
			key, isPublic := addr, public[addr]
			if fromISO {
				key = slot
				if reserved[slot] != addr {
					key = ""
				}
				if key == "" && addr == reserved["net0"] {
					continue // Keep the private reservation, not a competing row for an unverified NIC.
				}
				isPublic = key != "" && key != "net0"
			}
			if key != "" {
				seen[key] = true
			}
			add(row, isPublic, "guest")
		}
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Or(cmp.Compare(reserved[a], reserved[b]), cmp.Compare(a, b)) })
	for _, slot := range keys {
		addr := reserved[slot]
		key, isPublic := addr, public[addr]
		if fromISO {
			key, isPublic = slot, slot != "net0"
		}
		if addr != "" && !seen[key] && (fromISO || len(seen) == 0 || isPublic) {
			add(map[string]any{"addr": addr, "version": 4}, isPublic, "reserved")
		}
	}
	return out
}

// The installer gets only settings recorded in the VM or explicitly configured for its network.
// ipconfigN remains a reservation even after an agent reports the same address.
func (s *Service) installNetworkSettings(ctx context.Context, node string, cfg VMConfig, bridgeMTUs map[string]int) []any {
	// Resolve DNS only for static NICs. As with a seed, prefer the VM's nameserver,
	// then the provider's guest fallback and finally the node's configured DNS.
	staticDNS := sync.OnceValue(func() []any {
		servers := vmNameservers(cfg)
		if len(servers) == 0 {
			servers = s.guestDNS
		}
		if len(servers) == 0 {
			servers, _ = s.C.NodeDNS(ctx, node)
		}
		var dns []any
		for _, server := range servers {
			if ip, err := netip.ParseAddr(server); err == nil && ip.IsGlobalUnicast() && ip.Zone() == "" {
				dns = append(dns, ip.String())
			}
		}
		return dns
	})
	var nics []any
	keys := nicKeys(cfg)
	slices.SortFunc(keys, func(a, b string) int {
		x, _ := strconv.Atoi(a[3:])
		y, _ := strconv.Atoi(b[3:])
		return x - y
	})
	for _, key := range keys {
		nic := cfg.Str(key)
		row := map[string]any{"slot": key, "role": "public", "mode": "unknown"}
		if key == "net0" {
			row["role"] = "private"
		}
		if mac := nicMAC(nic); mac != "" {
			row["mac"] = mac
		}
		mtu := bridgeMTUs[nicBridge(nic)]
		for _, kv := range splitCommaKV(nic) {
			if kv[0] == "mtu" {
				if n, err := strconv.Atoi(kv[1]); err == nil && n > 1 {
					mtu = n
				}
			}
		}
		if mtu > 1 {
			row["mtu"] = mtu
		}
		ipcfg := cfg.Str("ipconfig" + key[3:])
		if addr, gateway := ipconfigStatic(ipcfg); addr != "" {
			if prefix, err := netip.ParsePrefix(addr); err == nil && prefix.Addr().Is4() {
				row["mode"], row["address"], row["prefix"] = "static", prefix.Addr().String(), prefix.Bits()
				if ip, err := netip.ParseAddr(gateway); err == nil && ip.Is4() {
					row["gateway"] = ip.String()
				}
				if dns := staticDNS(); len(dns) > 0 {
					row["dns"] = dns
				}
			}
		} else if slices.Contains(splitCommaKV(ipcfg), [2]string{"ip", "dhcp"}) {
			row["mode"] = "dhcp"
		}
		nics = append(nics, row)
	}
	return nics
}

// Read the applied SDN zone's known MTU (never a default or a pending change).
func (s *Service) installBridgeMTUs(ctx context.Context) map[string]int {
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil || len(vnets) == 0 {
		return nil
	}
	zones, err := s.C.ListSDNZones(ctx)
	if err != nil {
		return nil
	}
	byZone := map[string]int{}
	for _, zone := range zones {
		if zone.State == "" && zone.Pending == nil && zone.MTU > 1 {
			byZone[zone.Zone] = zone.MTU
		}
	}
	byBridge := map[string]int{}
	for _, vnet := range vnets {
		if vnet.State == "" && vnet.Pending == nil {
			byBridge[vnet.Vnet] = byZone[vnet.Zone]
		}
	}
	return byBridge
}
