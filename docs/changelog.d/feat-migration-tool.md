### Added

- **A tool CD that repairs a copied server before its first boot** (`images/migrate`): the first part of moving servers from
  VMware. It boots beside the copied disks without a network, finds the system, and sets the disk driver, the boot entry and the
  network card's address of common Linux servers; what it cannot repair safely it refuses and leaves as it was. The contract
  with the portal is in `images/migrate/CONTRACT.md`. Nothing uses it yet, and it was not tried with a real VMware server.
  Windows is not offered.
