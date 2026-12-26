### Changed

- **The platform BOM pins the builds for GPU node groups** (#1426, `deploy/platform/platform-bom.yaml`). New customer
  clusters and a new `pc-sandbox` use `proxmox-kamaji-cluster` 0.3.3. Existing clusters keep their chart. The platform
  cluster stays on 0.2.1. These pins replace no machine on an upgrade from 0.17.1 or 0.18.0-rc.1.
- **CAPMOX restarts on the seed and the platform cluster** with `v0.9.2-pc.5`. The installer pins the same build in
  `installer/playbooks/group_vars/all/versions.yml`. Chart `proxcloud-platform` 0.1.10 lets the portal check which node
  images are in use. To offer GPUs, [set up the cards and node image](docs/managed-k8s.md#gpu-node-groups).
