## 2026-12-26: node groups with GPUs

**What changed**
- New `internal/platform/project/cloud_kamaji_gpu.go`. A flavor with a GPU for a new node group becomes the chart's `machineGPUs`: the mapping
  for Kubernetes, the cards per node, the model and the taint. The node image with the driver is found by the tags of the templates when
  it is needed (`KamajiDriverImage`); a line of `imageVariants.nvidia` is the operator's pin.
- A group that has `machineGPUs` in the cluster's live values is filled from those, not from the catalog (`kamajiKeepGPUs`). For that a node group edit
  reads the cluster's Application once more, under the place lock (`kamaji.Service.LiveValues`).
- The placement takes cards off a Proxmox node as it does disk space (`SchedReq.Cards`). Free are the cards of `GPUPools`, less those promised to
  workers that have none yet (`pve.GPUPending`, `kamajiPendingGPUs`), counted against the VMs that `GPUPools` itself read.
- Every MachineDeployment of a GPU group names its cards (`proxcloud.io/machine-gpus`). `ReadLive` reads them, so a group that left the values holds its
  cards and its quota until its objects are gone, and the later pass deletes these objects too.
- The GPU quota has a lock of its own per project (`gpu-quota:<project>`), taken after the place lock by servers, node groups, restores and rollbacks
  alike, and counts servers, builds, restores and node groups in every location (`gpusUsed`). The operator's `GET /admin/project/{id}/gpu-usage`
  answers what node groups hold too (`ProjectGPUsHeld`).
- The portal writes one more row for a cluster's CAPMOX token, `PVEMappingUser` on the mapping (`GrantClusterGPUs`).
- New provider key `config.cluster.gpuNodeGroups`, off by default. It counts only while the platform BOM pins a CAPMOX build that attaches cards
  (`platformlife.Store.NodesGetGPUs`).

**Why**
- The nodes of a group are copies of one template, so what is chosen for them is fixed when the group is made. A flavor is no fixed size: read
  from the catalog at each edit, a second card in it would replace working GPU nodes, the old one first.
- The place lock is one per Proxmox and a GPU limit is one per project, so two locations could each give out the last GPU of the limit.
- An operator who sets the switch cannot see which build runs, and an older one makes nodes without cards and says nothing. The portal's account on the
  services cluster may not read Deployments, so the BOM answers.
- Cluster API replaces a GPU node by deleting it first. Two reads of the VMs, one for what is promised and one for what is in use, could each
  miss that node.
- The mapping and the image are looked up and not stored on the provider: a stored line would need somebody who removes it when a template goes.

**Diagrams updated:** none, as no container and no edge changes. `c3-components.md`: the rows GPU, Quota and Managed K8s create.
`c4-code.md`: the functions, and the quota step of a server create.

**Not verified:** with a CAPMOX build that attaches the cards, or on a machine with one.
