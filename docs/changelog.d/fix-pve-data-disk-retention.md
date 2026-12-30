### Fixed

- When deleting a Proxmox server and keeping its data volumes, retain ordinary disks even when their storage or filename
  contains `cloudinit`. Keep boot disks and CD drives out of the volume move. Check disk metadata before removing
  protection, before moving volumes, and before destroying the VM. Refuse to destroy it if a data disk remains or the
  disk layout cannot be verified (#1596, `internal/cloud/pve/holder.go`, `internal/cloud/pve/backup.go`).
