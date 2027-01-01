package main

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// peerGrants is pve.Service.Peers of a provider: the agreed peerings (peering.Repo.Grants) with the zone its networks are in and, for one
// with another location, the gateway node. Without a gateway in the configuration such a peering has no rule.
func peerGrants(agreed func(ctx context.Context, serviceID, projectID string) ([]pve.PeerGrant, error), es *externalservice.ExternalService) func(context.Context, string) ([]pve.PeerGrant, error) {
	cfg := es.PVENetworkConfig()
	return func(ctx context.Context, projectID string) ([]pve.PeerGrant, error) {
		all, err := agreed(ctx, es.ID, projectID)
		if err != nil {
			return nil, err
		}
		var out []pve.PeerGrant
		for _, g := range all {
			g.Zone = cfg.DefaultZone
			if len(g.Remote) > 0 {
				if cfg.Peering.Gateway == nil {
					continue
				}
				g.Gateway = cfg.Peering.Gateway.Node
			}
			out = append(out, g)
		}
		return out, nil
	}
}
