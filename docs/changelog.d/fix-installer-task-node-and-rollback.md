### Fixed

- On a Proxmox cluster of two or more nodes, the installer waits for an SDN apply on the node that runs it. Before, the
  sandbox network stage and `make add-node` could stop with `no such task` although Proxmox was still applying the
  change.
- Taking the management database back from `mgmt.ha: database` to `off` no longer stops when Argo CD refreshes the
  portal Application during the run.
