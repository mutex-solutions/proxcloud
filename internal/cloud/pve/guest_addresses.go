package pve

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"
)

// GuestAddress is an IPv4 address that Proxmox itself says a VM has on one of its NICs. The portal's own table of
// addresses can be older than the VMs (a restored database); this cannot.
type GuestAddress struct {
	Node    string
	VMID    int
	UUID    string // SMBIOS UUID from the same configuration as the NIC
	NIC     string // net0, net1, ...
	Network string // the vnet or bridge of the NIC
	IP      string
	Prefix  int    // 0: read from an ip filter, which does not say
	LB      string // the load balancer that owns it, for the address that moves between the VMs of a pair
}

// GuestAddresses reads the addresses that the VMs of the cluster have on one network. It leaves out templates, and the
// VMs of a node that does not answer: they do not run, and the services sync claims their addresses once they are read.
// Any other VM that cannot be read is an error, or its address would count as free.
//
// ponytail: one config read per VM, node by node in parallel. Keep the configs for some seconds if a site with
// thousands of VMs makes its attaches slow.
func (s *Service) GuestAddresses(ctx context.Context, network string) ([]GuestAddress, error) {
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	byNode := map[string][]ClusterResource{}
	for _, r := range rows {
		if r.Type == "qemu" && r.Template != 1 && !r.NodeDown {
			byNode[r.Node] = append(byNode[r.Node], r)
		}
	}
	found := make(chan []GuestAddress, len(byNode))
	g, gctx := errgroup.WithContext(ctx)
	for node, vms := range byNode {
		g.Go(func() error {
			var out []GuestAddress
			for _, r := range vms {
				var list []GuestAddress
				late := false
				gone, err := s.C.ReadListed(gctx, r, func(r ClusterResource) error {
					read, cancel := context.WithTimeout(gctx, gpuReadTimeout)
					defer cancel()
					cfg, err := s.C.GetVMConfig(read, r.Node, r.VMID)
					if err == nil {
						list, err = s.vmAddresses(read, r, cfg)
					}
					late = read.Err() != nil && gctx.Err() == nil
					return err
				})
				if gone {
					continue
				}
				if IsNodeUnreachable(err) || err != nil && late {
					slog.WarnContext(ctx, "pve: a node does not answer, the addresses of its VMs are not compared", "serviceId", s.ServiceID, "node", node, "err", err)
					break
				}
				if err != nil {
					return fmt.Errorf("pve: read the addresses of VM %d: %w", r.VMID, err)
				}
				out = append(out, list...)
			}
			found <- slices.DeleteFunc(out, func(a GuestAddress) bool { return a.Network != network })
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	close(found)
	var all []GuestAddress
	for out := range found {
		all = append(all, out...)
	}
	return all, nil
}

// CurrentGuestAddresses reads the NICs and identity in effect, not pending changes.
func (s *Service) CurrentGuestAddresses(ctx context.Context, node string, vmid int) ([]GuestAddress, error) {
	cfg, err := s.C.GetVMConfigCurrent(ctx, node, vmid)
	if IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.vmAddresses(ctx, ClusterResource{Node: node, VMID: vmid, Tags: cfg.Str("tags")}, cfg)
}

// HasGuestAddress reads the VM again and reports whether the same VM still has the address. A public one counts only while
// the card's ip filter allows it: an attach writes both, and a config that names another address is that of an old snapshot.
func (s *Service) HasGuestAddress(ctx context.Context, a GuestAddress) (bool, error) {
	now, err := s.CurrentGuestAddresses(ctx, a.Node, a.VMID)
	if err != nil || !slices.Contains(now, a) {
		return false, err
	}
	if a.NIC == "net0" || a.LB != "" { // a balancer's was read off the filter
		return true, nil
	}
	name := "ipfilter-" + a.NIC
	sets, err := s.C.ListVMIPSets(ctx, a.Node, a.VMID)
	if err != nil || !slices.ContainsFunc(sets, func(set IPSet) bool { return set.Name == name }) {
		return err == nil, err
	}
	entries, err := s.C.ListVMIPSetEntries(ctx, a.Node, a.VMID, name)
	return slices.ContainsFunc(entries, func(e IPSet) bool { return e.NoMatch == 0 && strings.TrimSuffix(e.CIDR, "/32") == a.IP }), err
}

// StaticAddress is the static IPv4 address that cfg gives a NIC. IP "" = it has none, and Network "" = there is no such NIC.
func StaticAddress(cfg VMConfig, nic string) GuestAddress {
	a := GuestAddress{NIC: nic, Network: nicBridge(cfg.Str(nic))}
	static, _ := ipconfigStatic(cfg.Str("ipconfig" + strings.TrimPrefix(nic, "net")))
	if p, err := netip.ParsePrefix(static); err == nil && p.Addr().Is4() {
		a.IP, a.Prefix = p.Addr().String(), p.Bits()
	}
	return a
}

// vmAddresses reads them off a VM's config: the static address of each ipconfigN. The public NIC of a load balancer
// pair and the port VM of a physical server have none there, and their ip filter holds the addresses they may use.
func (s *Service) vmAddresses(ctx context.Context, r ClusterResource, cfg VMConfig) ([]GuestAddress, error) {
	var out []GuestAddress
	var sets []IPSet
	listed := false
	lb := LBOfTags(r.Tags)
	uuid := vmConfigUUID(cfg)
	keys := nicKeys(cfg)
	slices.Sort(keys)
	for _, nic := range keys {
		a := StaticAddress(cfg, nic)
		a.Node, a.VMID, a.UUID = r.Node, r.VMID, uuid
		if a.IP != "" {
			out = append(out, a)
			continue
		}
		ipcfg := cfg.Str("ipconfig" + nic[3:])
		if ipcfg != "" || lb == "" && refuseMetalPort(r.Pool, r.Tags) == nil {
			continue
		}
		if !listed {
			var err error
			if sets, err = s.C.ListVMIPSets(ctx, r.Node, r.VMID); err != nil {
				return nil, err
			}
			listed = true
		}
		name := "ipfilter-" + nic
		if !slices.ContainsFunc(sets, func(set IPSet) bool { return set.Name == name }) {
			continue
		}
		entries, err := s.C.ListVMIPSetEntries(ctx, r.Node, r.VMID, name)
		if err != nil {
			return nil, err
		}
		a.LB = lb
		for _, e := range entries {
			if ip, err := netip.ParseAddr(strings.TrimSuffix(e.CIDR, "/32")); err == nil && ip.Is4() && !ip.IsUnspecified() {
				a.IP = ip.String()
				out = append(out, a)
			}
		}
	}
	return out, nil
}

// Addresses are those of the servers the last List answered, once they are proved (VerifyInventory). The private
// address of a Kubernetes worker is not among them: it is one of those its cluster holds, and stays when the worker goes.
func (p *ServerSyncProvider) Addresses(ctx context.Context) ([]GuestAddress, error) {
	if p.inventory == nil || !p.inventory.verified {
		return nil, nil
	}
	var out []GuestAddress
	for _, r := range p.listed {
		list, err := p.svc.vmAddresses(ctx, r, p.inventory.configs[r.VMID])
		if err != nil {
			return nil, err
		}
		for _, a := range list {
			if a.NIC != "net0" || !IsWorkerVM(r.Tags) {
				out = append(out, a)
			}
		}
	}
	return out, nil
}
