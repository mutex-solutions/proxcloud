package metal

import (
	"net"
	"net/netip"
	"strings"
)

// configDrive is what the installed system reads at its first boot: host name, SSH key and the leased address. The
// engine makes the disk from it. The agent never uses that address, so a frame from it comes from the installed system.
func configDrive(instance string, o RentalSelection, b NetworkBinding, mac string, dns []string, mtu int) map[string]any {
	services := []any{}
	for _, a := range dns {
		services = append(services, map[string]any{"type": "dns", "address": a})
	}
	return map[string]any{
		"meta_data": map[string]any{"uuid": instance, "name": o.Name, "hostname": o.Name, "public_keys": map[string]any{"default": strings.TrimSpace(o.SSHKey)}},
		"network_data": map[string]any{
			"links": []any{map[string]any{"id": "nic0", "type": "phy", "ethernet_mac_address": mac, "mtu": mtu}},
			"networks": []any{map[string]any{"id": "net0", "type": "ipv4", "link": "nic0", "network_id": "net0", "ip_address": b.IP,
				"netmask": net.IP(net.CIDRMask(netip.MustParsePrefix(b.CIDR).Bits(), 32)).String(),
				"routes":  []any{map[string]any{"network": "0.0.0.0", "netmask": "0.0.0.0", "gateway": b.Gateway}}}},
			"services": services,
		},
	}
}
