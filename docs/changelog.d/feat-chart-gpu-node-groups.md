### Added

- **The chart of customer clusters can render node groups with NVIDIA cards** (`proxmox-kamaji-cluster` 0.3.3, `machineGPUs` of a
  node group). The machines get cards of a Proxmox PCI mapping, the nodes their labels and a taint that keeps pods without a card
  off, and the cluster NVIDIA's device plugin. The autoscaler can grow such a group from 0. This is the chart alone: the portal
  still refuses a GPU flavor for a node group, no platform BOM pins this chart, and it needs a build of Cluster API's
  Proxmox provider that attaches the cards. Not run with a card yet ([docs](docs/managed-k8s.md#gpu-node-groups-in-the-cluster-chart)).

### Changed

- **A cluster without a GPU group renders in 0.3.3 what 0.3.2 rendered**, but for the chart's own version on the Deployment of its control
  plane. A move from 0.3.2 replaces no node, changes no add-on and restarts no API server. A portal upgrade moves no customer cluster. On a
  site of the installer `make install` moves the sandbox cluster to 0.3.3, and a Kubernetes provider that it registers for
  the first time pins it.
