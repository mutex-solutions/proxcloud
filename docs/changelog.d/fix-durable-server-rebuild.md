### Fixed

- Proxmox server rebuilds continue after an API restart. The API reports `REBUILD` while the worker copies and verifies the replacement boot disk, and blocks actions that would interfere with the swap.
- A rebuild that fails puts the old boot disk back with the startup data it had, so its first-boot setup does not run again.
- A server that is started in Proxmox while its boot disk is being replaced is stopped again, and the rebuild goes on or puts the old disk back.

### Upgrade notes

- Wait until old API replicas are drained before starting rebuilds during the upgrade, and let active rebuilds finish before rolling back.
