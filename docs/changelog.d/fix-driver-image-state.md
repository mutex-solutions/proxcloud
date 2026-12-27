### Fixed

- **Template updates** no longer shows a new NVIDIA image as deleted or an imported template as missing in the
  first seconds after its job. Proxmox's list of machines can be older than the job, so the page waits up to 30
  seconds before it says that a new image is gone (`internal/templateupdates`).
