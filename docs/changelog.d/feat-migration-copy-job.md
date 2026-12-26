### Added

- **Disk copies for migration.** Administrators can copy raw, qcow2 or vmdk files from a Proxmox import store to a stopped VM. The [migration API](docs/api.md#operator-disk-migrations) shows progress and supports cancel and retry. A copy starts only on request. It never boots the guest or changes the source files.
