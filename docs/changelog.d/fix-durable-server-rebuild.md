### Fixed

- Proxmox server rebuilds continue after an API restart. The API reports `REBUILD` while the worker copies and verifies the replacement boot disk, and blocks actions that would interfere with the swap.
- The worker checks for a queued HA start before swapping disks or restoring the old disk and its startup data. If the startup data cannot be restored, it verifies that the server and its HA request stay stopped through cleanup.
- A server that is started in Proxmox while its boot disk is being replaced is stopped again, and the rebuild goes on or puts the old disk back.

### Upgrade notes

- Let active rebuilds finish before upgrading or rolling back. Drain old API replicas before starting new rebuilds. An older job that cannot prove which disk moved stays locked; see [rebuild recovery](docs/durable-jobs.md).
