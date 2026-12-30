### Fixed

- When deleting a Proxmox server and keeping its data volumes, retain ordinary disks even when their storage or filename
  contains `cloudinit`. Keep boot disks and CD drives out of the volume move. Check disk metadata before removing
  protection and check it again before moving volumes; refuse to delete the server if those checks fail
  (`internal/cloud/pve/holder.go`, `internal/cloud/pve/backup.go`).
