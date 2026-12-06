### Upgrade notes

- **Managed Kubernetes: the portal's account on the management cluster needs `delete` on MachineDeployments** (#686,
  refs #667). On a managed-services platform, upgrade the platform with the portal: platform chart
  `proxcloud-platform` 0.1.4 carries the rule. On a management cluster set up from `deploy/mgmt-cluster/rbac.yaml`,
  apply the file again. Without the rule nothing fails: a node group that is removed keeps its workers, as before this
  release, and the API log has a warning with the cluster's id each time. With it, the first node group edit or
  upgrade of a cluster also deletes the workers of node groups that were removed before the upgrade and are still
  there: look at a cluster's servers before its next edit if a workload may still run on them.

### Fixed

- **Kubernetes: a node group that is removed loses its workers** (#686, refs #667,
  `internal/cloud/kamaji/service.go`, `internal/platform/project/cloud_kamaji.go`, `deploy/mgmt-cluster/rbac.yaml`,
  `deploy/charts/proxcloud-platform`). A node group left out of a node group edit went from the cluster's row at
  once, but its workers stayed, as servers of the project and on its bill, until the cluster was deleted. The portal
  changed the cluster's values and left the removal to ArgoCD's prune; Cluster API puts an owner reference on every
  MachineDeployment, and ArgoCD does not prune an owned object that left the manifests. After the values change of a
  node group edit and of an upgrade the portal now deletes every MachineDeployment of the cluster that the values no
  longer render: those of a removed group, and the one of a node that an edit or an upgrade takes out of a kept
  group's image. Cluster API then drains and deletes the machines; a worker is a server, and billed, until its VM is
  gone. The answer is the same as before (`UPDATING`, `UPGRADING`), also when a delete fails: the delete runs before
  the answer, a failed one does not stop the others, a warning is logged and the next edit or upgrade of the cluster
  tries again. The rule is cluster-wide, like the one on Machines; the code confines it to the project's namespace,
  the cluster's name label and a node group label, and a name the values do not render, and deletes nothing when the
  values render no MachineDeployment or hold an image entry the chart refuses. The removed group's machine and
  bootstrap templates and its MachineHealthCheck stay until the cluster is deleted. An upgrade that moves a group
  to an image on other nodes drains the workers on the old nodes once their replacements are ready (its own entry);
  the MCP tool `upgrade_kubernetes_cluster` says so and is annotated destructive, as `set_kubernetes_node_groups` is.
  Known limit: a change of the same cluster that crosses a node group removal can put the group back, and its
  workers are then made again (`docs/managed-k8s.md`, "A node group that is removed"). Checked by tests against the
  chart's own render and through the route; not run on a lab.
