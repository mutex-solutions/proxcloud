package pve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	left := func(rows []ClusterResource) error {
		for _, vm := range rows {
			if strings.HasPrefix(vm.Name, cluster+"-") || slices.Contains(strings.Split(vm.Tags, ";"), WorkerTagPrefix+cluster) {
				return WorkerLeft(cluster, vm)
			}
		}
		return nil
	}
	// Asked first: the inventory below refuses a locked VM before anybody has said that it is a worker.
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	if err := left(rows); err != nil {
		return err
	}
	inv, err := s.readVMInventory(ctx, project, cloud.TypeServer, nil, false)
	if err != nil {
		return err
	}
	if err := inv.completeNodes(ctx); err != nil {
		return err
	}
	if err := left(inv.page); err != nil {
		return err
	}
	for _, vm := range inv.page {
		if vm.Pool == pool && (vm.NodeDown || vm.Name == "" || vm.Status == "unknown") { // any server of the project: no command
			return fmt.Errorf("cluster worker inventory uncertain: VM %d (%s) on node %s", vm.VMID, vm.Name, vm.Node)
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

// WorkerLeft is the refusal to release a cluster while a VM with the name or the tag of its workers is left. The operator
// reads it, and only they can end it.
func WorkerLeft(cluster string, vm ClusterResource) error {
	unlock := ""
	if vm.Lock != "" {
		unlock = fmt.Sprintf(" It is locked (%s): wait for its task, or run qm unlock %d first when none runs.", vm.Lock, vm.VMID)
	}
	return fmt.Errorf("cluster %s: VM %d (%s) in pool %s may still be a worker, so the release of the cluster waits. When no Machine of the cluster has it and it holds nothing you need, destroy it on node %s: qm stop %d && qm destroy %d --purge.%s",
		cluster, vm.VMID, vm.Name, vm.Pool, vm.Node, vm.VMID, vm.VMID, unlock)
}

// RemoveLostClones destroys the VMs that a lost answer of Proxmox left behind: it finished the clone of a worker, CAPMOX did
// not hear of it and made another one under another ID. Such a VM stands in the project's pool with the worker's name, was
// never configured or started, and holds the cluster's release. The caller has seen that the cluster has no Machine any more.
// A VM goes only while its config is that of an untouched clone of a node image (lostClone), and only with the disks the
// config names. Proxmox itself refuses one that runs. Whatever stays, a failure too, is left to the look at the pool.
func (s *Service) RemoveLostClones(ctx context.Context, project, cluster string) {
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return
	}
	for _, r := range rows {
		if r.Type != "qemu" || r.Pool != s.PoolFor(project) || r.Template == 1 || r.NodeDown || r.Status != "stopped" || !strings.HasPrefix(r.Name, cluster+"-") {
			continue
		}
		if err := s.removeLostClone(ctx, project, cluster, &r); err != nil {
			slog.Warn("pve: a stopped VM with the name of a deleted cluster's worker stays", "cluster", cluster, "project", project, "vmid", r.VMID, "node", r.Node, "err", err)
			continue
		}
		slog.Info("pve: removed the left clone of a deleted cluster's worker", "cluster", cluster, "project", project, "vmid", r.VMID, "node", r.Node)
	}
}

func (s *Service) removeLostClone(ctx context.Context, project, cluster string, r *ClusterResource) error {
	ctx, release, err := s.beginHolders(ctx, project)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	if busy, err := s.rebuildTaskActive(ctx, r.Node, r.VMID); err != nil {
		return err
	} else if busy {
		return errors.New("a task of it is running")
	}
	return s.holderDelete(ctx, project, r, s.C.DeleteVMConfigDisks, func(cfg VMConfig) error { return lostClone(cfg, cluster) })
}

// lostClone is nil for the config of a worker's clone that nobody has touched since: the worker's name, the tags of its node
// image and not yet the cluster's, which CAPMOX sets right after the clone, no stamp of a server that the portal created, no
// lock, and no disk beside the one it boots from.
func lostClone(cfg VMConfig, cluster string) error {
	tags := cfg.Str("tags")
	if !strings.HasPrefix(cfg.Str("name"), cluster+"-") || !IsWorkerVM(tags) || WorkerCluster(tags) != "" || CreatedStamp(tags) != "" {
		return errors.New("it is not the untouched clone of a node image")
	}
	if lock := cfg.Str("lock"); lock != "" {
		return errors.New("it is locked: " + lock)
	}
	disks, err := keepServerDisks(cfg)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(disks, func(d VMDisk) bool { return !d.Boot && !d.CDROM }) {
		return errors.New("it has a disk beside its boot disk")
	}
	return nil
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
