package pve

// leftlock.go: Proxmox writes a lock into a VM's config for the length of a task, and the task takes it away at its end. A
// task that dies with its node or its worker leaves it. Every later action on the VM is then refused, and only an operator
// can end that: the API takes no lock away for a token.

import (
	"context"
	"slices"
	"strconv"
)

// LeftLocks returns the VMs of page, a read of the VM list from just now, whose lock no task holds: the VM's node lists no
// task at work on it, and after that the VM still has the lock. unsure are the locks, by VMID, of which it cannot tell: a task
// at work may hold the lock, the node is down, or a read failed, and err says why for one of those. One look is not enough to
// act on: a task may begin between the two reads.
func (c *Client) LeftLocks(ctx context.Context, page []ClusterResource) (left []ClusterResource, unsure map[int]string, err error) {
	ctx = freshReads(ctx)
	unsure = map[int]string{}
	tasks, failed := map[string][]NodeTask{}, map[string]error{}
	for _, r := range page {
		if r.Type != "qemu" || r.Lock == "" || r.Lock == "suspended" { // a VM suspended to disk keeps that lock until it starts
			continue
		}
		if r.NodeDown {
			unsure[r.VMID] = r.Lock
			continue
		}
		if _, read := tasks[r.Node]; !read && failed[r.Node] == nil {
			tasks[r.Node], failed[r.Node] = c.activeTasks(ctx, r.Node)
		}
		cause := failed[r.Node]
		if cause == nil {
			if slices.ContainsFunc(tasks[r.Node], func(t NodeTask) bool { return mayHoldLock(t, r) }) {
				unsure[r.VMID] = r.Lock
				continue
			}
			var cfg VMConfig
			if cfg, cause = c.GetVMConfigCurrent(ctx, r.Node, r.VMID); cause == nil {
				if cfg.Str("lock") == r.Lock {
					left = append(left, r)
				}
				continue
			}
		}
		unsure[r.VMID], err = r.Lock, cause
	}
	return left, unsure, err
}

// activeTasks are the tasks at work on a node, everybody's. Without Sys.Audit on the node Proxmox leaves out those of
// others, such as the site's own backup job, without a word: that is an error here.
func (c *Client) activeTasks(ctx context.Context, node string) ([]NodeTask, error) {
	if err := c.vmInventoryPermission(ctx, "/nodes/"+node, "Sys.Audit", false); err != nil {
		return nil, err
	}
	return c.nodeTasks(ctx, node, formVals{"source": "active", "limit": "1000"})
}

// mayHoldLock: a task is logged under its VM, but for two. A backup job of several VMs is logged under none, and a clone
// under its source while the lock is the new VM's.
func mayHoldLock(t NodeTask, r ClusterResource) bool {
	return t.EndTime == 0 && !t.isConsole() && (t.ID == strconv.Itoa(r.VMID) || t.Type == "vzdump" && t.ID == "" || t.Type == "qmclone" && r.Lock == "clone")
}
