### Fixed

- A Proxmox create, clone or image import that loses its VM id to another create's lock no longer retries the same
  id while `nextid` still advertises it without a config. Retries skip the ids lost by that operation and move on to
  the next free one (#1312, `internal/cloud/pve/cluster.go`, `internal/cloud/pve/write.go`,
  `internal/cloud/pve/imageimport.go`, `internal/cloud/pve/holder.go`, `internal/cloud/pve/holder_mutation.go`).
