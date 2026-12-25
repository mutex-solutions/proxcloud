### Upgrade notes

- **Deleting a worker of a Kubernetes cluster as a server is now refused.** A script or an agent that did it gets a `409` with
  `errors.details.reason` `cluster_machine`: use the cluster's action `REPLACE_MACHINE`, or lower the node group's count. A site
  that updates has nothing to do, no VM is touched, and a node that was lost this way before still comes back with **Replace** on
  the cluster's page. Until the first sync after the update the consoles can still show **Delete** on such a server; the API refuses it.
- **A worker of a node group that was removed can no longer be deleted as a server either.** It goes with the next change of the
  cluster's node groups or its next upgrade. If it stays after that, the portal may not delete MachineDeployments on the
  management cluster: [the role to apply](docs/managed-k8s.md#a-node-group-that-is-removed).

### Fixed

- **The server list no longer deletes a machine of a Kubernetes cluster** (`internal/platform/project/cloud_writes_pve.go`,
  `internal/cloud/pve/workerfw.go`). The delete destroyed the VM without the cluster's knowledge: the node group stayed a node
  short, and nothing replaced it. The portal, its API and the MCP tools refuse it and say what to do instead, and refuse a
  rebuild, a snapshot rollback and a restore from a backup of such a machine the same way. Power, resize and the rest stay. The
  VM's own tags decide, read from Proxmox at the request; without an answer nothing is deleted. A machine whose cluster is gone
  can still be deleted, and deleting a cluster, a project or an organization takes its machines as before
  ([API reference](docs/api.md#route-groups)).
- **A delete, rebuild, rollback or restore of a server stays with the VM it began with** (`pve.BindVM`,
  `internal/cloud/pve/write.go`). Proxmox gives the number of a deleted VM to the next one. A second delete of the same server that
  waited for the first could then destroy the new VM. It now ends with a `409`.
- **An answer of Proxmox without data no longer counts as an answer.** A VM list without data read as "the VM is gone", so a delete
  removed the server from the portal and left its VM running; it is a `502` now. A VM status without data no longer hides the VM's
  tags.
- **Both consoles link the cluster of such a server** and offer no **Delete** for it. Its row has the new field
  `server.k8sCluster`, the external id of the cluster.
- **The API reference says which name `REPLACE_MACHINE` takes**: that of the Cluster API Machine, which a renamed server no longer has.
