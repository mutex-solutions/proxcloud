## 2026-12-07: PR #773 a node group edit reads the cluster's MachineDeployments for its quota (refs #721)

**What changed:** no container or component. The quota of a node group edit (`kamajiEnforceQuota`,
`internal/platform/project/cloud_kamaji_create.go`) lists the cluster's MachineDeployments on the management cluster
(`kamaji.Service.MachineDeployments`, `internal/cloud/kamaji/service.go`) when the project has a limit: one more read on
the existing relation of the API to the management cluster, under the `get` and `list` rule the account already has. No
new write and no new right. The row Managed K8s create on Proxmox ([c3-components.md](c3-components.md)) says so.

**Why:** the server rows of a cluster's workers do not say which node group a worker is of, nor whether it is leaving.
The workers of a removed group whose MachineDeployment the portal could not delete stood in for workers of the cluster,
and an edit could take the project over its limit. Their object says both: it stands, or it is being deleted or gone.

**Files:** `internal/cloud/kamaji/service.go`, `internal/platform/project/cloud_kamaji_create.go`,
`internal/platform/project/cloud_kamaji.go`, `test/integration/kamaji_node_groups_test.go`, `docs/managed-k8s.md`,
`docs/api.md`.
