### Added

- **Operators can read the VMs of an ESXi import source.** `GET /api/v1/admin/service/{id}/esxi-vms` lists them, and
  `GET /api/v1/admin/service/{id}/esxi-vm` answers one VM's disks, firmware, network cards and last observed power. Both
  only read. They refuse a storage that is not an ESXi source, a VM the source does not list and a source that is
  unavailable ([ESXi import sources](../proxmox-permissions.md#esxi-import-sources)). File migrations are unchanged.
