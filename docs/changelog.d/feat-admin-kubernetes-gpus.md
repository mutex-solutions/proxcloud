### Upgrade notes

- **A site that updates and does nothing gets no node group with GPUs and loses nothing.** Without a PCI mapping that is marked for Kubernetes
  in the provider's `gpus` nothing opens. An upgrade of managed services, and `make upgrade` of the installer, may write one key on the Kubernetes provider,
  `config.cluster.gpuNodeGroups: true`, once the services cluster runs a provider build that attaches GPUs (`make services` brings it on a site of the installer).
  If `make upgrade` says that this build does not run alone yet, run it again. No node is replaced.
- **The managed-services script and stage 10 of the installer look for mappings of NVIDIA cards whose id begins with `k8s-`**, and let the portal give
  them to clusters. `make upgrade` runs stage 10. So if you have such a mapping for something else, make it again under another id **before you upgrade**.
- **Before you put an older build of the Cluster API provider back**, close node groups with GPUs and have them removed ([docs](docs/managed-k8s.md#gpu-node-groups)). The
  portal does not notice that change, and an older build makes nodes without their cards.
- **On a site with GeForce cards** node groups with them stay refused until you turn on **Offer the images for GeForce cards too** on the Proxmox provider's
  **GPU** tab.

### Added

- **The operator can set up GPUs for Kubernetes nodes without commands of his own** ([docs](docs/managed-k8s.md#gpu-node-groups)).
  - **Rights:** the script of step 2 of Managed services, and `make upgrade` or `make services` of the installer, write the rows in Proxmox for every such mapping.
    Run one of them again after you made a mapping.
  - **The provider build:** a platform run, or stage 60 of the installer after a look at the build that really runs, sets `config.cluster.gpuNodeGroups`.
    An older build ignores the cards, and then nothing is set. On a site made by hand `PUT /api/v1/admin/service/{id}/gpu-node-groups` does it
    ([docs](docs/api.md#provider-region--apiv1adminservice)).
  - **The Check:** six rows `kubernetes-gpu:…` in **Platform setup**, step 8, and in `?checks=all` of the connection test say what is still missing: provider
    build and chart, cards, rights, node image for each Kubernetes version and Proxmox node, GeForce cards, price rule. A Kubernetes provider that you closed
    is checked too, so you can prepare it before you open it.
- **GeForce cards are the operator's decision for node groups too** (`config.nvidiaDriver.geforce`, the switch that servers with
  the driver image have too; off by default). While it is off a new node group with such a card, and more nodes for one that is there, answer 409.
- **`config.notOffered: ["kubernetes-gpu"]`** on a Kubernetes provider closes it for new node groups with GPUs and for more nodes of those that are there (403). Groups that run, their upgrades
  and autoscaling within the maximum go on. No upgrade opens it again.

Not run on a Proxmox node with GPUs yet.

### Fixed

- **Two saves of one provider at the same time** no longer take back `config.notOffered`, `config.nvidiaDriver` or `config.cluster.gpuNodeGroups` from each other.
- **Unpriced flavors** (`GET /api/v1/admin/service/{id}/unpriced-flavors`, **Platform setup**): a price rule that is limited to the region or the provider of the
  site counts now. Such a flavor was listed as unpriced although it is billed.
