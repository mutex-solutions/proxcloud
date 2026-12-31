package dbaas

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// EgressPublic is the value of config.database.egressFence that keeps public addresses open.
const EgressPublic = "public"

// lookupStore resolves the backup store's name; a test replaces it.
var lookupStore = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// SetBlockedRanges wires the operator's blocked ranges (config.network.blockedCidrs of the Proxmox providers), which the
// fence refuses beside every address that is not public.
func (s *Service) SetBlockedRanges(f func(context.Context) ([]string, error)) { s.blockedRanges = f }

// inClusterName reports a name only the database cluster can resolve. Cilium matches what is behind a Service, never the
// Service's address, so no rule of the portal can name such a store.
func inClusterName(host string) bool {
	host = strings.TrimSuffix(host, ".")
	_, err := netip.ParseAddr(host)
	return err != nil && (!strings.Contains(host, ".") || strings.HasSuffix(host, ".svc") || strings.Contains(host, ".svc."))
}

// publicEgress are the rules egressFence "public" adds to the fence: public IPv4 without the operator's ranges, and the
// address and port of an operator's backup store, which is mostly private. An error where the store has no address now:
// a fence without it would stop the WAL archive, until pg_wal fills the volume.
func (s *Service) publicEgress(ctx context.Context) ([]any, error) {
	if !s.cfg.EgressPublic {
		return nil, nil
	}
	var blocked []string
	if s.blockedRanges != nil {
		var err error
		if blocked, err = s.blockedRanges(ctx); err != nil {
			return nil, err
		}
	}
	rules := []any{map[string]any{"toCIDRSet": []any{map[string]any{"cidr": "0.0.0.0/0", "except": kamajik8s.NotPublic(blocked)}}}}
	if b := s.cfg.Backup; b.Enabled() && !b.PlatformManaged {
		u, err := url.Parse(b.Endpoint)
		if err != nil || u.Hostname() == "" {
			return nil, errors.New("dbaas: config.database.backup.endpoint is no URL")
		}
		var addrs []netip.Addr
		if a, err := netip.ParseAddr(u.Hostname()); err == nil {
			addrs = []netip.Addr{a}
		} else if addrs, err = lookupStore(ctx, u.Hostname()); err != nil {
			return nil, fmt.Errorf("dbaas: the address of the backup store: %w", err)
		}
		var to []any
		for _, a := range addrs {
			a = a.Unmap().WithZone("")
			to = append(to, netip.PrefixFrom(a, a.BitLen()).String())
		}
		if len(to) == 0 {
			return nil, errors.New("dbaas: the backup store's name has no address")
		}
		port := cmp.Or(u.Port(), map[string]string{"http": "80"}[u.Scheme], "443")
		rules = append(rules, map[string]any{"toCIDR": to,
			"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": port, "protocol": "TCP"}}}}})
	}
	return rules, nil
}

// fence writes the egress fence into the namespaces of projects. One that refuses it does not keep the others open.
func (s *Service) fence(ctx context.Context, projects ...string) error {
	if !s.cfg.EgressFence || len(projects) == 0 {
		return nil
	}
	public, err := s.publicEgress(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range projects {
		if err := s.api.ApplyCR(ctx, "cilium.io", "v2", "ciliumnetworkpolicies", egressFencePolicy(id, s.serviceID, s.cfg, public...)); err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", id, err))
			if errors.Is(err, kamajik8s.ErrUnreachable) {
				break
			}
		}
	}
	return errors.Join(errs...)
}

// SyncEgressFence brings the fence of every project with a database of this provider up to date: one that was there
// before the key, and one whose backup store or blocked ranges changed. It restarts nothing.
func (s *Service) SyncEgressFence(ctx context.Context) error {
	if !s.cfg.EgressFence {
		return nil
	}
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return err
	}
	projects := map[string]bool{}
	for _, app := range apps {
		if id := digStr(app, "metadata", "labels", LabelProject); id != "" {
			projects[id] = true
		}
	}
	return s.fence(ctx, slices.Sorted(maps.Keys(projects))...)
}
