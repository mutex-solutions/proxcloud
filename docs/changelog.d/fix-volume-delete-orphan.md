### Fixed

- **Proxmox: a volume that outlives its server keeps its row** (#675, refs #663, `internal/cloud/pve/holder.go`,
  `internal/cloud/pve/backup.go`, `internal/platform/project/cloud_writes_pve.go`, `docs/api.md`). Deleting a server
  without `?deleteVolumes=true` keeps its data volumes: each moves to the project's holder VM, where Proxmox gives it a
  new volid named after the holder. The delete archived the volume's row and the sync inserted one for the new volid, so
  after the delete the tenant found a new volume under a new id, named `vm-<holder vmid>-disk-N` whatever name it had
  been given, with a new creation date and a new bill item. A holder takes the lowest free vmid, so that volid can be
  the very one a standalone volume deleted just before had, and the new row then read as the deleted volume coming back.
  No deleted disk came back: the row was the server's own data volume. The row now follows the disk to the holder, as it
  does after an attach to another server and after a retype: same id, creation date and bill item, with the status
  `available` and the name the tenant gave it. A volume that was never named still shows a derived name, now the disk's
  file name (`vm-<holder vmid>-disk-N`) where it was `<server>-<slot>`. The follow is best effort and sets no move mark:
  when a sync runs between the move and the follow, when the project's disks cannot be listed then (asked up to six
  times, 2 s apart, since a new holder is listed late), or when the disk in the holder's slot has another storage or
  size than the row, the volume gets a new row as before, and a warning names the reason. What a server's delete keeps
  and destroys is unchanged, and `docs/api.md` now says it: a plain delete keeps the data volumes, still billed, and
  `?deleteVolumes=true` destroys them. Checked against a fake Proxmox API
  (`TestKeepServerVolumesAnswersWhereEachDiskWent`); the test of the whole delete against PostgreSQL
  (`TestVolumeActionsKeepRowsEqualDisks`, "DELETE of a server keeps its data volume's row") was compiled and not run.
  Not verified on a lab.
- **Proxmox: a snapshot or a backup the server does not have answers 404** (#675, refs #663,
  `internal/cloud/pve/snapshot.go`, `internal/cloud/pve/backup.go`, `internal/platform/project/cloud_writes_pve.go`).
  `DELETE_SNAPSHOT` with a name the server does not have started the delete task at Proxmox, the task failed, and the
  answer was `502` "The compute backend is unavailable". The snapshot is now looked up first and a missing one answers
  `404` with the server and the name. `ROLLBACK_SNAPSHOT` with such a name, and `RESTORE_BACKUP` or `DELETE_BACKUP` with
  a backup that is not the server's, answered `409`; they answer `404` too. Checked against a fake Proxmox API
  (`TestSnapshotGuards`, `TestBackupOwnership`); the case added to the test of the customer console's defect D8 was
  compiled and not run. Not verified on a lab.
- **Proxmox: a volume create says what `sizeGiB` has to be** (#675, refs #663,
  `internal/platform/project/cloud_writes_pve.go`). A `sizeGiB` of 0 or below answered `400` "sizeGiB is required"; the
  message now says it is a whole number of at least 1.
- **MCP: three tool descriptions say what the API does** (#675, refs #663, `internal/platform/mcp/tools_client.go`).
  `create_server_snapshot` gave the name as a letter and then 2 to 40 characters, where the API takes 2 to 40 in all;
  `create_volume` did not list the optional `name` or the least `sizeGiB`; `enable_server_protection` did not say that a
  provider that cannot protect servers refuses with `409` and the reason.
