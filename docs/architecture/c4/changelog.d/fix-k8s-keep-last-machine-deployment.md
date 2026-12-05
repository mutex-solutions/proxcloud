## 2026-12-05: the cluster read deletes a kept node group's replaced MachineDeployment (#714, refs #667)

**What changed:** no container or component. `kamaji.Service.PruneMachineDeployments`
(`internal/cloud/kamaji/service.go`) no longer deletes at once the MachineDeployment that the values do not render
when its node group is still in the values: it waits until the group's rendered MachineDeployments have the group's
count of ready replicas. The delete then comes from a second place: the read of a project's clusters
(`kamaji.ClusterSyncProvider.List`, `pruneReplaced`), which the services sync (`syncjob.syncKamajiService`) and the
tenant's list and read of a cluster (`refreshKamajiClusters`) run. So the relation of the API to the management
cluster has a write on a read path: a `GET` of a cluster, or the sync, can delete a MachineDeployment of that
cluster. A removed group's MachineDeployments are deleted as before, by `SET_NODE_GROUPS` and `UPGRADE` only. No new
rule: the pass reads with `get` and `list` and deletes with the `delete` of chart `proxcloud-platform` 0.1.4. The row
of Managed Kubernetes ([c3-components.md](c3-components.md)) says so.

**Why:** an upgrade or an edit that moved a kept node group to an image on other Proxmox nodes drained every worker
of the group with the answer, before one replacement existed. The object cannot be deleted by the request any more,
because the request ends before the replacements are ready, and without a later pass the old workers would stay and
be billed until the cluster's next edit: the defect of #667 again for this case. The sync is the pass that needs no
request; the read makes it follow the tenant's own polling.

**Files:** `internal/cloud/kamaji/service.go`, `internal/cloud/kamaji/syncprovider.go`, `docs/managed-k8s.md`,
`docs/api.md`, `internal/platform/mcp/tools_client.go`.
