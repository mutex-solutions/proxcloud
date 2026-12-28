### Added

- **A building block for ESXi migration** (`internal/cloud/pve/esxisource.go`). The reader checks the VM's path,
  BIOS UUID and ordered disks before reporting power. Tests replay inventory and metadata from a standalone ESXi host;
  confirming power-off requires a 60-second gap between two matching reads. The portal does not call this reader yet.
  File migrations are unchanged.
