package pve

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// VerifyClusterWorkersGone requires a complete, stable VM census, not just
// an empty filtered listing. This proof says nothing about physical workers.
func (s *Service) VerifyClusterWorkersGone(ctx context.Context, project, cluster, pool string) error {
	if project == "" || cluster == "" || pool == "" || s.PoolFor(project) != pool {
		return cloud.ErrClusterLifecycle
	}
	acl, err := s.C.completeVMVisibility(ctx)
	if err != nil {
		return err
	}
	inv, err := s.readVMInventory(ctx, project, cloud.TypeServer, nil, false)
	if err != nil {
		return err
	}
	if err := inv.completeNodes(ctx); err != nil {
		return err
	}
	for _, vm := range inv.page {
		if strings.HasPrefix(vm.Name, cluster+"-") || slices.Contains(strings.Split(vm.Tags, ";"), WorkerTagPrefix+cluster) ||
			(vm.Pool == pool && (vm.NodeDown || vm.Name == "" || vm.Status == "unknown")) {
			return errors.New("cluster worker inventory still occupied or uncertain")
		}
	}
	page, err := s.C.inventoryVMPage(ctx, pool)
	if err != nil {
		return err
	}
	if vmPageManifest(page, "", nil) != vmPageManifest(inv.page, "", nil) {
		return cloud.ErrClusterLifecycle
	}
	after, err := s.C.completeVMVisibility(ctx)
	if err != nil {
		return err
	}
	if after != acl {
		return cloud.ErrClusterLifecycle
	}
	return ctx.Err()
}

// VerifyClusterTokensGone requires affirmative inventory, including when a
// previous revoke may have succeeded without returning its answer.
func (c *Client) VerifyClusterTokensGone(ctx context.Context, cluster string) error {
	for _, user := range []string{capiUser, csiUser} {
		tokens, err := c.ListUserTokens(ctx, user)
		if err != nil {
			return err
		}
		if tokens == nil || slices.ContainsFunc(tokens, func(t UserToken) bool { return t.TokenID == "" || t.TokenID == cluster }) {
			return cloud.ErrClusterLifecycle
		}
	}
	return ctx.Err()
}
