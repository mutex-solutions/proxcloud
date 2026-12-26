## 2026-12-26: The operator sets up GPUs for Kubernetes nodes

**What changed**
- New provider key `config.notOffered` of a Kubernetes provider (`ExternalService.Offers`); its one name today is `kubernetes-gpu`. A new node
  group with GPUs, and more nodes for one that is there, answer 403 with it. No platform run and no installer writes it.
- `config.nvidiaDriver.geforce` of the Proxmox provider is asked for both too (`kamajiNoGeForce`). A card is a GeForce card by its name in
  `GET /nodes/{node}/hardware/pci` (`internal/cloud/pve/nvidia.go`), a new read of the portal with the right it has (`Sys.Audit` on `/`).
- `config.cluster.gpuNodeGroups` belongs to the platform run on the row of an installation (`providerOwned`, `installationConfig`): it is true once the
  run's BOM pins a CAPMOX build that attaches cards, at a digest. On a site of the installer stage 60 reads the Deployment on the services
  cluster, and once its rollout has ended calls the new `PUT /admin/service/{id}/gpu-node-groups`, which writes the key where it is absent, with the row locked.
- A save of a provider keeps `config.notOffered`, `config.nvidiaDriver` and that key as the locked row has them, unless the save changes them (`switchConfig`,
  and `keepNvidiaDriver` for the second, where the answer about the licence is kept whatever the save says).
- New ACL rows on `/mapping/pci/<mapping>`, for each mapping of NVIDIA cards whose id begins with `k8s-`: `PVEMappingUser` for `capmox@pve`,
  `ProxCloudKubeMint` and `ProxCloudPlatform` for the portal's user and token (`KubernetesGPUACLs`). The managed-services script, which now also reads
  the mappings with `pvesh`, and installer stage 10 write them.
- New rows `kubernetes-gpu:…` of the connection test (`internal/platform/admin/kubernetesgpus.go`). The setup status has them in its step for managed services.

**Why**
- An older CAPMOX ignores the cards of a node and says nothing, so who has seen the build has to say that the site can. Whether the operator wants to is another
  question: a run that wrote one key for both would open again what he had closed.
- With a build that attaches cards, node groups with GeForce cards would have been open at once. NVIDIA licenses GeForce software for cards one owns and
  not for data centres, so a person decides.
- Proxmox takes `Permissions.Modify` alone for a row on a mapping, and that right on `/mapping/pci` would reach the cards of servers. So the rows are on each
  mapping, and somebody who is root on Proxmox has to write them after the mapping is made.
- What is missing was seen only when a customer was refused, one reason at a time.

**Diagrams updated:** none, as no container and no edge changes. `c3-components.md`: the rows Admin provider tools and GPU. `c4-code.md`: three functions.

**Not verified:** on a Proxmox node with GPUs, or with a CAPMOX build that attaches them.
