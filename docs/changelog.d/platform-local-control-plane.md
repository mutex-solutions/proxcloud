### Added

- Source support for a new platform's three control plane machines to clone on three Proxmox hosts, each from its own
  template (refs #1225; `deploy/capmox`, `deploy/charts/proxmox-kamaji-cluster`, `internal/platformlife`). The current
  BOM still refuses this option. No existing installation moves, and no node-loss recovery time has been verified.
