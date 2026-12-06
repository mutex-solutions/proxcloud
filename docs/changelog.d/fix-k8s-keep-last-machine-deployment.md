### Upgrade notes

- **Managed Kubernetes: the old workers of a node group that was moved to other Proxmox nodes go at the first sync**
  (#714, refs #667). Where an upgrade or a node group edit on v0.14.0 or before took a node out of a kept group's image,
  the MachineDeployment on that node stayed, with its workers. From v0.14.1 the services sync and every read of the
  cluster delete it, with no request, when the group has its `count` of ready workers on its other nodes: look at
  such a cluster's servers before the upgrade if a workload is pinned to them. It needs `delete` on
  MachineDeployments, as the removal of a node group does (platform chart `proxcloud-platform` 0.1.4).

### Fixed

- **Kubernetes: a node group that moves to other nodes keeps its workers until the new ones are ready** (#714, refs
  #667, `internal/cloud/kamaji/service.go`, `internal/cloud/kamaji/syncprovider.go`). With the delete of the
  MachineDeployments the values no longer render, an upgrade or an edit that moved a kept node group to an image on
  other Proxmox nodes deleted the group's old MachineDeployments with the answer: every worker of the group was
  drained at once, and the group had none until the replacements had joined; on a cluster whose chart is older than
  0.1.13 nothing had checked that the new nodes have room. A MachineDeployment the values no longer render, of a
  group the values still hold, is now deleted only when the group's rendered MachineDeployments together have the
  group's `count` of ready replicas (`status.readyReplicas`, each counted up to its `spec.replicas` and up to what
  the values place on its node, so a worker that a scale-down in the same edit takes away is not counted). It is deleted
  with no further request, by the next services sync (every 15 minutes) or list or read of the project's clusters.
  A group that left the values loses its MachineDeployments at once, as before, and only at a node group edit or an
  upgrade. No answer changes (`UPDATING`, `UPGRADING`). Nothing bounds the wait: while the replacements are not
  ready the old workers stay, serve and are billed, and the group's `progress` says what a new one waits for. Old
  and new workers are servers of the project together for that time: the usage counts them all, no request is
  refused for it at the move, and the group's `replicas` and `ready_replicas` read up to twice its `count`. The MCP
  tool `upgrade_kubernetes_cluster` and `docs/managed-k8s.md` ("A node group that is removed") say so. Checked by
  tests at the service, through the route, the sync and the read; not run on a lab.
