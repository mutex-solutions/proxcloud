### Fixed

- **Proxmox: a volume that outlives its server keeps its row** (#675, refs #663, `internal/cloud/pve/holder.go`,
  `internal/cloud/pve/backup.go`, `internal/cloud/repo.go`, `internal/cloud/resource.go`,
  `internal/platform/project/cloud_writes_pve.go`, `docs/api.md`, `docs/cloud-integration.md`,
  `docs/vm-inventory-safety.md`). Deleting a server without `?deleteVolumes=true` keeps its data volumes: each moves
  to the project's holder VM, where Proxmox gives it a new volid named after the holder. The delete archived the
  volume's row and the sync inserted one for the new volid, so after the delete the tenant found a new volume under a
  new id, named `vm-<holder vmid>-disk-N` whatever name it had been given, with a new creation date and a new bill
  item. A holder takes the lowest free vmid, so that volid can be the very one a standalone volume deleted just before
  had, and the new row then read as the deleted volume coming back. No deleted disk came back: the row was the
  server's own data volume. The row now follows the disk to the holder, as it does after an attach to another server
  and after a retype: same id, creation date and bill item, with the status `available` and the name the tenant gave
  it. A volume that was never named still shows a derived name, now the disk's file name (`vm-<holder vmid>-disk-N`)
  where it was `<server>-<slot>`. Before the retire, with the provider's seed lock held, the delete marks the rows of
  the server's data volumes as moving, as an attach to another server does, and holds the marks until its follow is
  over. A sync that runs during the delete then keeps the rows: the task poller runs one after the tasks the delete
  itself makes, and without the mark that sync archived the row before it could follow. The delete marks only a row
  that has no mark or one older than 3 hours, and its clear, on every way out, removes only the mark it set. A retype
  or an attach of the same volume holds no lock the delete holds and marks without that condition: one that read the
  row before the delete marked it can write its own mark over the delete's and clear it early, and a row that follows
  loses whatever mark it has. A sync can then archive the row and the volume gets a new row, as before; no mark is
  left by that. The follow removes a row the new volid already has only when that is this project's volume row made
  since the delete marked, a sync's early sighting of the same disk; any other row there, a stale one or another
  project's on a reused vmid, stays, and the row does not follow. The volume gets a new row as before, and a warning
  names the reason, when another move's mark is on its row, when the project's disks cannot be listed after the delete
  (asked up to six times, 2 s apart, since a new holder is listed late), or when the disk in the holder's slot has
  another storage or size than the row. Known limit: an API process that dies during such a delete leaves its marks,
  as a retype or an attach that dies leaves its own. So does a delete whose clear fails after the follow and again
  when the delete returns, with the process alive; each failure is logged as `pve delete: clear the move mark`.
  Nothing ends such a mark by itself, at any age. While a volume row is marked the project is unproved at every sync:
  its volume reconcile is refused, and with it what `docs/vm-inventory-safety.md` lists under "What an unproved
  inventory holds back", the provider's seed sweep included. Deleting the server again ends the mark if that delete
  succeeds, and once the mark is 3 hours old also if it fails after its own marking; `docs/vm-inventory-safety.md` ("A
  volume row left marked as moving") says what to check and what ends a mark when nobody repeats the delete. What a
  server's delete keeps and destroys is unchanged, and `docs/api.md` now says it: a plain delete keeps the data
  volumes, still billed, and `?deleteVolumes=true` destroys them. Checked against a fake Proxmox API
  (`TestKeepServerVolumesAnswersWhereEachDiskWent`) and, for the whole delete, against a fake Proxmox API with
  PostgreSQL (`TestVolumeActionsKeepRowsEqualDisks`, the cases named "DELETE ...": a sync during the delete, a delete
  that fails after the move, another move's mark, the mark a dead delete left, a row of another project or an older
  one under the new volid; `TestMarkMovingIfUnchanged`), which run in the integration step of the CI job `go-test`.
  Not verified on a lab.
- **Proxmox: a snapshot or a backup the server does not have answers 404** (#675, refs #663,
  `internal/cloud/pve/snapshot.go`, `internal/cloud/pve/backup.go`, `internal/platform/project/cloud_writes_pve.go`).
  `DELETE_SNAPSHOT` with a name the server does not have started the delete task at Proxmox, the task failed, and the
  answer was `502` "The compute backend is unavailable". The snapshot is now looked up first and a missing one answers
  `404` with the server and the name. `ROLLBACK_SNAPSHOT` with such a name, and `RESTORE_BACKUP` or `DELETE_BACKUP` with
  a backup that is not the server's, answered `409`; they answer `404` too. Checked against a fake Proxmox API
  (`TestSnapshotGuards`, `TestBackupOwnership`) and by the case added to the test of the customer console's defect D8
  (`TestCustomerConsoleAcceptanceDefects`), which runs in the integration step of the CI job `go-test`. Not verified on
  a lab.
- **Proxmox: a volume create says what `sizeGiB` has to be** (#675, refs #663,
  `internal/platform/project/cloud_writes_pve.go`). A `sizeGiB` of 0 or below answered `400` "sizeGiB is required"; the
  message now says it is a whole number of at least 1.
- **MCP: three tool descriptions say what the API does** (#675, refs #663, `internal/platform/mcp/tools_client.go`).
  `create_server_snapshot` gave the name as a letter and then 2 to 40 characters, where the API takes 2 to 40 in all;
  `create_volume` did not list the optional `name` or the least `sizeGiB`; `enable_server_protection` did not say that a
  provider that cannot protect servers refuses with `409` and the reason.
