### Upgrade notes

- **The upgrade of the platform to this release replaces the pods of these controllers once** (See #1339): CloudNativePG, its backup plugin, the
  controller of proxmox-csi and, with MariaDB, its operator and the webhook. No database, object store, customer API server or machine restarts for it.
  For some seconds no database fails over and no volume is attached. The plan names them in the row `evictAfterSeconds`. An upgrade of the
  portal alone changes nothing: a platform that stays on its release keeps these pods, and its lost machines are left to Kubernetes as before.
- **From then on the portal acts when a `system` machine is off** (See #1339), without a setting. A `system` VM that is shut down for longer than about
  a minute counts too: its pods leave for the other `system` machine, where they stayed for five minutes before, and do not move back. The other
  machine needs room for them. A site with one `system` machine sees no change. On a local storage an object store moves only when the other
  machine is on the same Proxmox node. `PROXCLOUD_JOBS_MAINTENANCE_ENABLED=false` turns it off, with the other maintenance jobs.

### Added

- **Object storage comes back sooner when its machine loses its power** (See #1339), with a second `system` machine that its storage
  reaches. On a test site it was away for 121 and 123 seconds, against 10 minutes without this: Kubernetes kept the volume with the machine until it was back. The portal lets it go once Proxmox says that the VM is stopped. A machine that is
  only slow or cut off from the network, and one on a Proxmox node that does not answer, is never treated as off
  ([details](docs/managed-services.md#a-system-machine-that-is-off)).

### Changed

- **The operators of databases and the volume controller leave a lost machine after 30 seconds** (See #1339), not after 300. No database fails
  over while its operator is away.
