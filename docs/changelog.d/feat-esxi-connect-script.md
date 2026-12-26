### Added

- **ESXi import scripts.** In Platform setup, operators can connect a trusted ESXi host as a read-only import source.
  Proxmox asks for the VMware password on the node and checks the certificate by default. Disconnect asks for the
  storage ID and stops if a local VM still uses the source. [Permissions](docs/proxmox-permissions.md#esxi-import-sources)
  (`internal/cloud/pve/setupscript.go`).
