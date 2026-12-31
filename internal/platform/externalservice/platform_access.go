package externalservice

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
)

// Only the address fields of this location's installation. platformlife imports this package.
type platformSite struct {
	Spec struct {
		ObjectStore struct {
			Enabled      *bool
			AdminSources []string
		}
		Seed     struct{ APISources []string }
		Network  struct{ Gateway string }
		Clusters []struct{ MetalLBRange string }
	}
	excluded []netip.Prefix
}

func (site *platformSite) exclude(ranges ...string) {
	for _, r := range ranges {
		// Non-addresses (e.g. the sandbox SNAT mode "node") name no particular IPv4.
		prefixes, _ := pve.IPv4Prefixes([]string{r})
		site.excluded = append(site.excluded, prefixes...)
	}
}

// Known tenant source addresses are never maintenance addresses, even on automatic import.
func (s *Service) platformSite(ctx context.Context, es *ExternalService) (*platformSite, error) {
	var site platformSite
	if es.ID != "" {
		if _, err := s.repo.installations.FindOne(ctx, pgdoc.M{"serviceId": es.ID, "status.phase": pgdoc.M{"$ne": "removed"}}, &site); err != nil {
			return nil, err
		}
		var shares []ExternalService
		if err := s.repo.col.Find(ctx, pgdoc.M{"config.provider": "truenas"}, &shares); err != nil {
			return nil, err
		}
		for i := range shares {
			if at := shares[i].namedLocation(); at == "" || at == es.ID {
				site.exclude(strList(shares[i].Config["snatSources"])...)
			}
		}
	}
	n := es.PVENetworkConfig()
	site.exclude(n.CIDRPool, site.Spec.Network.Gateway)
	site.exclude(n.SandboxCIDRs...)
	for _, network := range n.PublicNetworks {
		site.exclude(network.CIDR)
		site.exclude(network.Ranges...)
	}
	for _, c := range site.Spec.Clusters {
		site.exclude(c.MetalLBRange)
	}
	installer, _ := es.Config["installerNetwork"].(map[string]any)
	site.exclude(strList(installer["loadBalancers"])...)
	site.exclude(strList(installer["ingressAddresses"])...)
	site.exclude(str(installer["ingress"]), str(installer["sandboxIngress"]))
	sb, _ := es.PVESandboxConfig()
	site.exclude(sb.Nodes...)
	site.exclude(sb.LoadBalancers...)
	site.exclude(sb.SNAT, sb.Proxy.Address)
	return &site, nil
}

// Exclude the node interfaces Proxmox knows about: a tenant leg or an exit node can
// translate many customers to one of these addresses. Read inventory only when adding
// addresses, never on a customer request. An unreported translation is not detectable.
func (site *platformSite) excludeNodes(ctx context.Context, location *ExternalService) {
	c, err := pve.New(location.PVEConfig())
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addresses, _, _ := c.NodeAddresses(ctx)
	site.exclude(addresses...)
}

func (site *platformSite) addresses(list []string) ([]string, error) {
	if len(list) > 8 {
		return nil, fmt.Errorf("Platform addresses: enter at most 8 addresses or subnets")
	}
	out := make([]string, 0, len(list))
	for _, raw := range list {
		c := strings.TrimSpace(raw)
		if !strings.Contains(c, "/") {
			c += "/32"
		}
		p, err := netip.ParsePrefix(c)
		if err != nil || !p.Addr().Is4() || !p.Addr().IsGlobalUnicast() || p.Bits() < 24 || p != p.Masked() {
			return nil, fmt.Errorf("Platform addresses: %q must be a single IPv4 address or a network from /24 to /32 without host bits", raw)
		}
		if slices.ContainsFunc(site.excluded, p.Overlaps) {
			return nil, fmt.Errorf("Platform addresses: %s overlaps a tenant, public, load balancer or translated source range. Use an address dedicated to the portal", p)
		}
		if !slices.Contains(out, p.String()) {
			out = append(out, p.String())
		}
	}
	return out, nil
}

// NormalizePlatformAccess validates a complete operator setting, not a partial merge. Clearing it
// takes an explicit empty array; null or a misspelled field must not turn access on or off.
func (s *Service) NormalizePlatformAccess(ctx context.Context, es *ExternalService) error {
	block, _ := es.Config["platformAccess"].(map[string]any)
	items, ok := block["cidrs"].([]any)
	list := strList(items)
	enabled, has := block["enabled"]
	if !has {
		enabled = true
	}
	for key := range block {
		if key != "cidrs" && key != "enabled" {
			return fmt.Errorf("config.platformAccess: unknown field %q", key)
		}
	}
	if _, valid := enabled.(bool); !valid || !es.IsProxmox() || !ok || len(items) != len(list) {
		return fmt.Errorf("config.platformAccess requires cidrs (an array of addresses) and optionally enabled (true or false) on a Proxmox provider")
	}
	if len(list) == 0 {
		es.Config["platformAccess"] = pgdoc.M{"enabled": enabled, "cidrs": []any{}}
		return nil
	}
	site, err := s.platformSite(ctx, es)
	if err != nil {
		return fmt.Errorf("Platform addresses: could not read the location's networks")
	}
	if es.ID != "" {
		// Use only the registered connection, never an address in the proposed save.
		stored, err := s.Get(ctx, es.ID)
		if err != nil {
			return fmt.Errorf("Platform addresses: could not read the location's provider")
		}
		site.excludeNodes(ctx, stored)
	}
	cidrs, err := site.addresses(list)
	if err != nil {
		return err
	}
	entries := make([]any, len(cidrs))
	for i, c := range cidrs {
		entries[i] = c
	}
	es.Config["platformAccess"] = pgdoc.M{"enabled": enabled, "cidrs": entries}
	return nil
}

// PlatformCIDRs resolves the location, never a region or the first provider.
func (s *Service) PlatformCIDRs(ctx context.Context, es *ExternalService) ([]string, error) {
	cidrs, _, err := s.ClusterPlatformCIDRs(ctx, es, "")
	return cidrs, err
}

// ClusterPlatformCIDRs are the addresses for a cluster of es whose workers are on the Proxmox provider computeID. It
// counts only for a Kubernetes provider without a location of its own; with computeID "" the only Proxmox provider is
// taken. known is false when such a provider has several to choose from: the caller then has to say which.
func (s *Service) ClusterPlatformCIDRs(ctx context.Context, es *ExternalService, computeID string) (cidrs []string, known bool, err error) {
	if s == nil {
		return nil, true, nil
	}
	id, err := s.LocationOf(ctx, es)
	if err != nil {
		return nil, false, err
	}
	if id == "" && es.IsKamaji() {
		if id = computeID; id == "" {
			var pves []ExternalService
			if err := s.repo.col.Find(ctx, pgdoc.M{"config.provider": "proxmox"}, &pves); err != nil {
				return nil, false, err
			}
			if len(pves) > 1 {
				return nil, false, nil
			}
			if len(pves) == 1 {
				id = pves[0].ID
			}
		}
	}
	if id == "" {
		return nil, true, nil
	}
	location, err := s.repo.FindByID(ctx, id)
	if err != nil || location == nil || !location.IsProxmox() {
		return nil, err == nil, err
	}
	cidrs, problems, err := s.usablePlatformAccess(ctx, location)
	if len(problems) > 0 {
		slog.WarnContext(ctx, "platform addresses left out", "location", id, "reasons", problems)
	}
	return cidrs, err == nil, err
}

// PlatformAddressNotes says which stored addresses of a Proxmox provider are not applied, for its page.
func (s *Service) PlatformAddressNotes(ctx context.Context, location *ExternalService) ([]string, error) {
	if s == nil || !location.IsProxmox() {
		return nil, nil
	}
	_, problems, err := s.usablePlatformAccess(ctx, location)
	return problems, err
}

// Recheck the exclusions on use: a new pool or translated source can make a stored address unsafe. Only that one is left
// out, the others stay.
func (s *Service) usablePlatformAccess(ctx context.Context, location *ExternalService) (cidrs, problems []string, err error) {
	block, _ := location.Config["platformAccess"].(map[string]any)
	list := strList(block["cidrs"])
	if enabled, set := block["enabled"]; set && enabled != true || len(list) == 0 {
		return nil, nil, nil
	}
	site, err := s.platformSite(ctx, location)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range list {
		ok, err := site.addresses([]string{c})
		if err != nil {
			problems = append(problems, err.Error()+". It is not applied to any database or cluster")
			continue
		}
		cidrs = append(cidrs, ok...)
	}
	return cidrs, problems, nil
}

// FillPlatformAccess is also run by the regular sync, for installations made since startup.
// The conditional write and its audit event commit together. An operator's [] is not absent.
func (s *Service) FillPlatformAccess(ctx context.Context, log AuditLog) error {
	var locations []ExternalService
	missing := pgdoc.M{"$exists": false}
	if err := s.repo.col.Find(ctx, pgdoc.M{"config.provider": "proxmox", "config.platformAccess": missing}, &locations); err != nil {
		return err
	}
	for i := range locations {
		es := &locations[i]
		site, err := s.platformSite(ctx, es)
		if err != nil {
			return err
		}
		list, source := site.Spec.ObjectStore.AdminSources, "object store admin sources"
		if enabled := site.Spec.ObjectStore.Enabled; len(list) == 0 || enabled != nil && !*enabled {
			list, source = site.Spec.Seed.APISources, "seed API sources"
		}
		if len(list) == 0 {
			continue
		}
		site.excludeNodes(ctx, s.Decrypt(es))
		cidrs, err := site.addresses(list)
		if err != nil {
			slog.WarnContext(ctx, "could not import platform addresses", "location", es.ID, "err", err)
			continue
		}
		if log == nil {
			return fmt.Errorf("cannot import platform addresses without an audit log")
		}
		access := pgdoc.M{"enabled": true, "cidrs": cidrs}
		err = s.repo.db.WithTx(ctx, func(ctx context.Context) error {
			wrote, err := s.repo.col.SetFieldsOne(ctx, pgdoc.M{"_id": es.ID, "config.platformAccess": missing},
				pgdoc.M{"config.platformAccess": access, "config.platformAccessSource": source}, nil)
			if err != nil || !wrote {
				return err
			}
			ev := audit.SystemEvent()
			ev.Action, ev.Outcome = audit.ActionUpdate, audit.OutcomeSuccess
			ev.ResourceType, ev.ResourceID, ev.ResourceDisplayName = "EXTERNAL_SERVICE", es.ID, es.Name
			ev.Changes = []audit.PropertyChange{{Field: "config.platformAccess", NewValue: access}, {Field: "config.platformAccessSource", NewValue: source}}
			return log(ctx, ev)
		})
		if err != nil {
			return err
		}
	}
	return nil
}
