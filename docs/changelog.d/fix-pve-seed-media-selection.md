### Fixed

- **Proxmox seed updates leave ordinary VM disks alone.** A storage name containing `cloudinit` no longer makes a
  boot or data disk look like a cloud-init drive. A slot is reused only when its configuration identifies CD media
  without conflicting disk information. Current and legacy ProxCloud seed CDs and Proxmox template cloud-init drives
  are still recognized. Dotted storage IDs remain valid for slot selection, without changing storage cleanup
  (`internal/cloud/pve/seed.go`).
