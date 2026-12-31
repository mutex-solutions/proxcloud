### Added

- Customer ISOs and installing a server from an ISO can now be offered on Proxmox VE 9.3.1 (build `4cbab754a7da645d`), with the BIOS and UEFI profiles and with VirtIO or SATA/e1000 devices. The nodes need `qemu-server` 9.2.24 and `libpve-storage-perl` 9.1.26 or newer. Windows 11 is not qualified yet.

### Fixed

- A server installed from an ISO now has the CPU of its node, as a server made from an image has. Before, the installers of Enterprise Linux 9 and 10 stopped with a kernel panic.
- A server installed from an ISO now always starts the installer before its blank disk. Proxmox often stored another boot order than the one asked for.
- An ISO import or upload now refuses a VMDK descriptor without its usual comment line.
