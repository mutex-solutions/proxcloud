### Fixed

- Servers from a customer ISO with UEFI firmware (or the Windows profile) could not be created on Proxmox VE with the
  documented permissions: Proxmox refused the tags sent with the create. They are now written with the first change
  after it (`internal/cloud/pve/media_install.go`).
- When Proxmox refuses or fails the build of a server, the API log now gives its reason instead of only "The compute
  backend is unavailable". The text the customer sees is unchanged.
