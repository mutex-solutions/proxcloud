### Added

- Operators can [attach and detach a Stage A physical machine](../metal-a.md#attach-and-detach-the-machine) with `POST /admin-api/v1/metal/leases/{id}/port` and read the wanted and the confirmed stage with `GET`. The portal checks each port every 30 seconds. A port that was changed outside the portal is closed and its lease is quarantined; a disabled project closes the port until it is enabled again.

### Changed

- A return, a quarantine or a drift report now closes the port of the machine. A retirement deletes the port VM before it releases the address, and is refused while the port is not confirmed closed.
- The machine job of a rental site (inspection, erase) does not run with `PROXCLOUD_JOBS_MAINTENANCE_ENABLED=false`, so a portal on a restored database never goes on erasing disks.
