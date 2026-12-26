### Upgrade notes

- **A site that updates and does nothing keeps its clusters as they are**, and no node is replaced. A node group with a GPU flavor is still refused, now with
  409 and what the operator has to do. For servers with a GPU the quota check changes: see Changed.
- **Turn node groups with GPUs on in this order** ([docs](docs/managed-k8s.md#gpu-node-groups)): CAPMOX `v0.9.2-pc.5` or later, cluster chart
  0.3.3, a mapping with cards for Kubernetes and [its rows in Proxmox](docs/proxmox-permissions.md#gpus-for-kubernetes-nodes), a node image with the
  driver, which **Add NVIDIA driver** makes. An older CAPMOX makes the nodes without their cards, so `config.cluster.gpuNodeGroups` on the Kubernetes provider does nothing while the platform
  BOM pins one.
- **Do not go back to an older version while a cluster has such a group.** That version refuses every node group edit of the cluster.

### Added

- **Node groups with NVIDIA GPUs** (`internal/platform/project/cloud_kamaji_gpu.go`). The customer picks a flavor with a GPU, at create or in
  `SET_NODE_GROUPS`. The portal finds the node image with the driver, takes the cards from the mapping that is set apart for Kubernetes, and
  lets the cluster's Proxmox token use it. Not run with a card yet.
  - The nodes go where the image, the room and enough free cards are. Cards for the maximum of an autoscaled group are held from the
    start. They are counted under one lock per Proxmox, and a node that is being replaced, or whose group was removed and is not gone yet,
    keeps its cards.
  - A group keeps its size, cards, image, taint and the model it is billed as when the operator changes the flavor or the mapping. With every card in use, or over a
    limit that was lowered, other groups can still be edited and the cluster upgraded.
  - An upgrade is refused, before anything changes, while the driver image for the new version is missing on a Proxmox node that the
    group uses.
  - `node_groups[]` answers `gpu_model` and `gpu_count`, and `LIST_FLAVORS` says with `gpuFor` whether servers or node groups can get a flavor.

### Changed

- **The GPU quota counts over all locations of a project, also what is still being built.** A server that was being built at one location did not count for
  a request at another one, so both could pass a limit of one. Node groups count at their maximum, for servers and restores too, and
  `quota-usage` shows what they have not used yet as `gpu.reserved`. A request that waits 30 seconds for another check of the project answers 409.
- **A restore or a rollback that gives a server GPUs back holds them in the quota from its start.** Another request could take them until the server's
  row was read again. After a restore that failed they stay counted for up to 2 hours, as the server's cards stay its own.
- **A node group whose flavor got a GPU later can be edited again.** Every node group edit of such a cluster was refused. The group stays one without GPUs.
- `gpu-info` and `gpu-capacity` count the cards held for nodes that are not made yet as in use.
- `GET /api/v1/admin/project/{id}/gpu-usage` answers what node groups hold beyond their nodes as `reserved`, as the customer's `quota-usage` does, and
  `reservedAvailable: false` when it could not be read.
- A server create that fails because its card went to Kubernetes meanwhile also names the other way out: another flavor.
- The cluster chart 0.3.3 refuses a count of a GPU group that is written as `"08"`. It took it for 0, which removes the group's nodes.
