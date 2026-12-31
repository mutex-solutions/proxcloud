### Added

- A new platform's three control plane machines can run on three Proxmox hosts, one on each, cloned from the host's own
  template (refs #1225; `deploy/capmox`, `deploy/charts/proxmox-kamaji-cluster`, `internal/platformlife`). No existing installation moves, and no node-loss recovery time has been verified.
