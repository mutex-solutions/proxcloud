package pve

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
)

// PrepareRunnerSite creates only the runner namespace, never qualification or
// a VM. The caller holds the site SDN lock and checks provider/tenant claims.
func (s *Service) PrepareRunnerSite(ctx context.Context, nodes []string, cidr, gateway string) (retErr error) {
	prefix, _, ok := runnerSubnet(cidr, gateway)
	if !ok || len(nodes) == 0 || len(nodes) > 64 || s.ApplyGuardOff {
		return conflictf("Check the runner subnet, gateway, nodes and SDN apply guard")
	}
	nodes = slices.Sorted(slices.Values(nodes))
	for i, node := range nodes {
		if node == "" || strings.ContainsAny(node, ",;") || i > 0 && nodes[i-1] == node {
			return conflictf("Specify distinct runner nodes")
		}
	}
	c := s.C
	if err := c.RunnerClusterReady(ctx, nodes...); err != nil {
		return fmt.Errorf("check the cluster nodes: %w", err)
	}
	networks, err := c.nodeNetworks(ctx)
	if err != nil {
		return fmt.Errorf("read the node networks: %w", err)
	}
	addresses, complete, err := c.NodeAddresses(ctx)
	if err != nil {
		return fmt.Errorf("read the node addresses: %w", err)
	}
	if !complete || len(addresses) == 0 {
		return ErrRunnerVMIdentity
	}
	// The runner route would take precedence over a wider network of a node.
	for _, raw := range append(addresses, networks...) {
		if p, err := netip.ParsePrefix(raw); err != nil || prefix.Overlaps(p) {
			return conflictf("The runner subnet overlaps the node network %s", raw)
		}
	}
	readPool := func() (*PoolInfo, error) {
		pool, err := c.GetPool(ctx, RunnerVMPool)
		if err != nil {
			return nil, fmt.Errorf("read the runner pool: %w", err)
		}
		if pool == nil {
			return nil, nil
		}
		if pool.PoolID != RunnerVMPool || pool.Comment != RunnerPoolComment {
			return nil, conflictf("The runner pool name is already in use")
		}
		for _, m := range pool.Members {
			if m.Type != "qemu" || m.Template != 0 || !IsBuildName(m.Name) {
				return nil, conflictf("The runner pool has an unexpected member")
			}
		}
		return pool, nil
	}
	pool, err := readPool()
	if err != nil {
		return err
	}
	readNetwork := func(ctx context.Context) (*runnerNetwork, error) {
		n, err := c.readRunnerNetwork(ctx, cidr, gateway, nil)
		if err != nil {
			return nil, err
		}
		if pool == nil && n.Zone.Zone != "" {
			return nil, conflictf("The runner zone already exists without the managed pool")
		}
		members := ParseNodeList(n.Zone.Nodes)
		slices.Sort(members)
		if n.Zone.Zone != "" && !slices.Equal(members, nodes) || n.VNet.Vnet != "" && n.VNet.Alias != RunnerPoolComment {
			return nil, conflictf("The runner zone or vnet belongs to another configuration")
		}
		return n, nil
	}
	n, err := readNetwork(ctx)
	if err != nil {
		return err
	}
	if n.applied() {
		return c.runnerNodesReady(ctx, nodes, 0)
	}

	// A fresh lock refuses all staged edits. Only an interrupted runner
	// creation needs allow-pending; repeat the inventory under the lock.
	resume := n.Zone.State == "new" || n.VNet.State == "new" || n.Subnet.State == "new"
	var token string
	if err := c.post(ctx, "/cluster/sdn/lock", formVals{"allow-pending": pbool(resume)}.values(), &token); err != nil || token == "" {
		// Proxmox makes the directory at the first SDN create, not at a lock.
		var ae *APIError
		if errors.As(err, &ae) && strings.Contains(ae.Message, "/etc/pve/sdn/") && strings.Contains(ae.Message, "No such file or directory") {
			return conflictf("This site has no SDN configuration directory yet: run mkdir /etc/pve/sdn once on one cluster node, then retry")
		}
		if errors.As(err, new(*ApplyRefused)) { // it names the command that ends a left lock
			return err
		}
		reason := "Cannot lock the Proxmox SDN configuration; check pending edits and locks"
		if err != nil {
			reason += ": " + err.Error()
		}
		return &ApplyRefused{Reason: reason}
	}
	defer func() {
		if token == "" { // Proxmox releases the lock at commit.
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		// Never roll back the cluster or force an unlock. The DELETE URL
		// contains the token, so do not propagate transport errors.
		if err := c.delete(cleanup, "/cluster/sdn/lock", url.Values{"lock-token": {token}}, nil); err != nil {
			retErr = errors.Join(conflictf("Check the Proxmox SDN lock before retrying runner preparation"), retErr)
		}
	}()
	locked := context.WithValue(ctx, sdnLockKey{}, token)
	n, err = readNetwork(locked)
	if err != nil {
		return err
	}
	if n.applied() {
		return c.runnerNodesReady(ctx, nodes, 0)
	}
	if err := c.checkRunnerSDNChanges(locked); err != nil {
		return err
	}
	if err := s.BeforeApply(locked); err != nil {
		return err
	}
	if pool == nil {
		if err := c.CreatePool(ctx, RunnerVMPool, RunnerPoolComment); err != nil {
			return fmt.Errorf("create the runner pool: %w", err)
		}
		// CreatePool also succeeds on an already-existing pool.
		if pool, err = readPool(); err != nil || pool == nil {
			return errors.Join(ErrRunnerVMIdentity, err)
		}
	}
	if n.Zone.Zone == "" {
		if err := c.CreateSDNZone(locked, RunnerZone, "simple", map[string]string{"nodes": strings.Join(nodes, ",")}); err != nil {
			return fmt.Errorf("create the runner zone: %w", err)
		}
	}
	if n.VNet.Vnet == "" {
		if err := c.CreateSDNVnet(locked, RunnerVNet, RunnerZone, RunnerPoolComment, 0); err != nil {
			return fmt.Errorf("create the runner vnet: %w", err)
		}
	}
	if n.Subnet.Subnet == "" {
		if err := c.CreateSDNSubnet(locked, RunnerVNet, SubnetOpts{CIDR: cidr, Gateway: gateway, SNAT: true}); err != nil {
			return fmt.Errorf("create the runner subnet: %w", err)
		}
	}
	if err := s.ApplyAndWait(locked); err != nil {
		return fmt.Errorf("apply the runner network: %w", err)
	}
	token = ""
	if pool, err = readPool(); err != nil || pool == nil {
		return errors.Join(ErrRunnerVMIdentity, err)
	}
	if n, err = readNetwork(ctx); err != nil || !n.applied() {
		return errors.Join(ErrRunnerVMIdentity, err)
	}
	return c.runnerNodesReady(ctx, nodes, runnerReloadWait)
}

// runnerReloadWait bounds the wait for the node reloads that an apply starts. A var for tests.
var runnerReloadWait = time.Minute

// runnerNodesReady checks what each node loaded: the apply task ends OK also
// while a node still reloads its network, or after that reload failed.
func (c *Client) runnerNodesReady(ctx context.Context, nodes []string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		var missing []string
		for _, node := range nodes {
			var vnets []struct{ Vnet, Status string }
			err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/sdn/zones/"+RunnerZone+"/content", nil, &vnets)
			if err != nil || !slices.ContainsFunc(vnets, func(v struct{ Vnet, Status string }) bool {
				return v.Vnet == RunnerVNet && v.Status == "available"
			}) {
				missing = append(missing, node)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if !time.Now().Before(deadline) || !sleepCtx(ctx, time.Second) {
			return conflictf("The runner network is not available on node %s. Check the network reload task there, fix its error, apply that node's network configuration again and retry", strings.Join(missing, ", "))
		}
	}
}

// nodeNetworks lists the IPv4 network of every interface that a node's saved
// network configuration gives one. A node that cannot answer is an error.
func (c *Client) nodeNetworks(ctx context.Context) ([]string, error) {
	members, err := c.Members(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for node := range members {
		var ifaces []struct{ CIDR string }
		if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/network", nil, &ifaces); err != nil {
			return nil, err
		}
		for _, i := range ifaces {
			if i.CIDR != "" {
				out = append(out, i.CIDR)
			}
		}
	}
	return out, nil
}

// The global commit also writes these objects. None belong to runners, even
// if Proxmox reports only a new or deleted row without a pending payload.
func (c *Client) checkRunnerSDNChanges(ctx context.Context) error {
	type change struct {
		State   string
		Pending any
	}
	clean := func(rows []change) bool {
		return rows != nil && !slices.ContainsFunc(rows, func(r change) bool { return r.State != "" || r.Pending != nil })
	}
	pending := url.Values{"pending": {"1"}}
	for _, path := range []string{"controllers", "prefix-lists", "route-maps/entries"} {
		var rows []change
		if err := c.get(ctx, "/cluster/sdn/"+path, pending, &rows); err != nil {
			return fmt.Errorf("read the pending changes to SDN %s: %w", path, err)
		}
		if !clean(rows) {
			return &ApplyRefused{Reason: "Cannot confirm no pending changes to SDN " + path}
		}
	}
	var all struct{ Fabrics, Nodes []change }
	if err := c.get(ctx, "/cluster/sdn/fabrics/all", pending, &all); err != nil {
		return fmt.Errorf("read the pending changes to SDN fabrics: %w", err)
	}
	if !clean(all.Fabrics) || !clean(all.Nodes) {
		return &ApplyRefused{Reason: "Cannot confirm no pending changes to SDN fabrics"}
	}
	return nil
}
