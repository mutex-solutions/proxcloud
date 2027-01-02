### Fixed

- **A server that stayed locked after its node or a task failed.** A backup, snapshot or other Proxmox task that died could
  leave the server locked. The customer was told for ever to try again in a moment, and no operator was told. The portal now
  finds a lock that no task has held for 5 minutes. The provider's page names the VM, its project, its node and the command
  that unlocks it, with a log line (`alert=pve_lock_left`), an audit event, the metric `proxcloud_provider_left_locks` and the
  new alert `ProxCloudServerLocked`. The customer reads that the operation was cut off and to contact support. The portal never
  unlocks a VM itself.
- A VM locked by a backup or a snapshot no longer stops the removal of other customers' start-up CDs and installer ISOs, or the
  release of their addresses, anywhere in the cluster.
- A project deletion that fails on something after its servers are gone, such as an ISO or an address, now gives the reason
  at the project.
- **A snapshot that was cut off halfway** was listed and billed like a good one and could not be deleted. It is now shown as
  incomplete, is neither billed nor counted in the disk quota, and can be deleted. A rollback to it is refused.

### Upgrade notes

- If you copied `alerts.yaml` to your own Prometheus or imported the dashboard, do it again for the new alert and its panel.
- Servers that are locked like this today are named a few minutes after the upgrade.
