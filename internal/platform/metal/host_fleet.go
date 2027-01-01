package metal

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

type Member struct {
	ServiceID string
	Node      string
	Address   string
	Disks     []pve.NodeDisk
}

type FleetReader interface {
	Read(context.Context) ([]Member, error)
}

// Fleet reads all registered Proxmox clusters, including disabled providers and closed nodes.
type Fleet struct {
	Services *externalservice.Service
}

func (f Fleet) Read(ctx context.Context) ([]Member, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	services, err := f.Services.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return nil, errors.New("could not list Proxmox providers")
	}
	const parallel = 8
	type cluster struct {
		client  *pve.Client
		members []Member
	}
	clusters := make([]cluster, len(services))
	group, read := errgroup.WithContext(ctx)
	group.SetLimit(parallel)
	for i, es := range services {
		if !es.IsProxmox() {
			continue
		}
		group.Go(func() error {
			who := fmt.Sprintf("Proxmox provider %q", es.ID)
			client, err := pve.New(es.PVEConfig())
			if err != nil {
				return fmt.Errorf("%s: could not connect", who)
			}
			addresses, err := client.Members(read)
			if err != nil {
				return fmt.Errorf("%s: could not read the cluster members", who)
			}
			nodes, err := client.AllNodes(read)
			if err != nil {
				return fmt.Errorf("%s: could not read which nodes are online", who)
			}
			online := make(map[string]bool, len(nodes))
			for _, n := range nodes {
				if _, ok := addresses[n.Node]; !ok {
					return fmt.Errorf("%s: node %q is missing from the cluster member list", who, n.Node)
				}
				online[n.Node] = n.Status == "online"
			}
			var members []Member
			for node, address := range addresses {
				a, err := netip.ParseAddr(address)
				if err != nil || a.Zone() != "" || a.IsUnspecified() || node == "" {
					return fmt.Errorf("%s: member %q has no usable address", who, node)
				}
				if !online[node] {
					return fmt.Errorf("%s: member %q is not online", who, node)
				}
				members = append(members, Member{ServiceID: es.ID, Node: node, Address: a.Unmap().String()})
			}
			clusters[i] = cluster{client, members}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	group, read = errgroup.WithContext(ctx)
	group.SetLimit(parallel)
	for _, c := range clusters {
		for i := range c.members {
			m := &c.members[i]
			group.Go(func() error {
				disks, err := c.client.NodeDisks(read, m.Node)
				if err != nil {
					return fmt.Errorf("Proxmox provider %q: could not read disks of member %q", m.ServiceID, m.Node)
				}
				m.Disks = disks
				return nil
			})
		}
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var members []Member
	for _, c := range clusters {
		members = append(members, c.members...)
	}
	if err := refuseDuplicateCluster(members); err != nil {
		return nil, err
	}
	return members, nil
}

func refuseDuplicateCluster(members []Member) error {
	providers := make(map[string]string, len(members))
	for _, m := range members {
		if other, ok := providers[m.Address]; ok && other != m.ServiceID {
			return fmt.Errorf("%w: the cluster is registered twice: member %q has the same address in providers %q and %q", ErrConflict, m.Node, other, m.ServiceID)
		}
		providers[m.Address] = m.ServiceID
	}
	return nil
}

func diskSerialKey(serial string) string { return strings.ToUpper(strings.TrimSpace(serial)) }

func refuseMember(members []Member, serviceID, node, address string, serials []string) error {
	if err := refuseDuplicateCluster(members); err != nil {
		return err
	}
	wanted := make(map[string]bool, len(serials))
	for _, serial := range serials {
		if key := diskSerialKey(serial); key != "" && key != "UNKNOWN" {
			wanted[key] = true
		}
	}
	for _, m := range members {
		if m.ServiceID == serviceID && strings.EqualFold(m.Node, node) || m.Address == address {
			return fmt.Errorf("%w: the name or address belongs to Proxmox member %q", ErrConflict, m.Node)
		}
		for _, d := range m.Disks {
			if wanted[diskSerialKey(d.Serial)] {
				return fmt.Errorf("%w: a disk belongs to Proxmox member %q", ErrConflict, m.Node)
			}
		}
	}
	return nil
}

func (r *Maintainer) checkHostMembers(ctx context.Context, h Host, serials []string) error {
	members, err := r.Fleet.Read(ctx)
	if err != nil {
		return err
	}
	if err := refuseMember(members, h.ServiceID, h.Node, h.Address, serials); err != nil {
		return err
	}
	cidr, _ := netip.ParsePrefix(r.Hosts.CIDR)
	for _, m := range members {
		a, _ := netip.ParseAddr(m.Address)
		if m.ServiceID == h.ServiceID && cidr.Contains(a) {
			return nil
		}
	}
	return fmt.Errorf("%w: no member of Proxmox provider %q has an address in hosts.cidr", ErrConflict, h.ServiceID)
}
