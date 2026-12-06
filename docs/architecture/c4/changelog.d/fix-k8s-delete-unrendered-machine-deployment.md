## 2026-12-04: the portal deletes the MachineDeployments a cluster's values no longer render (#686, refs #667)

**What changed:** no container or component. The relation of the API to the management cluster gains a second write on
Cluster API objects: `kamaji.Service.PruneMachineDeployments` (`internal/cloud/kamaji/service.go`), called after the
values change of the cluster actions `SET_NODE_GROUPS` and `UPGRADE` (`internal/platform/project/cloud_kamaji.go`),
deletes each MachineDeployment of the cluster whose name the Application's values do not render. The provider's
service account gets `delete` on `machinedeployments.cluster.x-k8s.io` (`deploy/mgmt-cluster/rbac.yaml`, chart
`proxcloud-platform` 0.1.4, not tagged or pinned by the platform BOM yet). The rows of the chart
([c2-containers.md](c2-containers.md)) and of Managed Kubernetes ([c3-components.md](c3-components.md)) say so.

**Why:** a node group taken out of a cluster kept its workers, as servers of the project and on its bill, until the
cluster was deleted. The removal was left to ArgoCD's prune, but Cluster API puts an owner reference on every
MachineDeployment, and ArgoCD does not prune an owned object that left the manifests. The grant is cluster-wide,
because the project namespaces are made at run time; the code confines it to the project's namespace, the cluster's
name label and a node group label, a name the values do not render, and nothing when the values render none. A
failed delete does not fail the action: the next edit or upgrade of the cluster sweeps again.

**Files:** `internal/cloud/kamaji/service.go`, `internal/platform/project/cloud_kamaji.go`,
`deploy/mgmt-cluster/rbac.yaml`, `deploy/charts/proxcloud-platform/{Chart.yaml,templates/provider-rbac.yaml}`,
`internal/platformlife/testdata/proxcloud-platform-platform.golden.yaml`, `docs/managed-k8s.md`.
