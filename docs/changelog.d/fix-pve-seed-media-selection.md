### Fixed

- **Proxmox seed updates leave ordinary VM disks alone.** A storage name containing `cloudinit` no longer makes a
  boot or data disk look like a cloud-init drive. A slot is reused only when its configuration identifies CD media
  without conflicting disk information. Current and legacy ProxCloud seed CDs are still recognized
  (`internal/cloud/pve/seed.go`).
