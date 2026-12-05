### Upgrade notes

- **Proxmox: look once for volume rows that hold another project's disk** (#697, refs #692, `docs/billing.md`). Only
  for a site with more than one project on one Proxmox provider. Until this release a write made for a new VM's
  project could land on the volume row another project still had under the reused VM number (see Security). No sync
  repairs a row written that way: its project's sync logs `VM exists outside the expected pool` for `VOLUME` at every
  run and stops before that project's networks, security groups and isolation. `docs/billing.md`, "Volume rows that
  hold another project's disk, from older releases", has a query that lists such rows and one that removes them; the
  project that was billed for the row has paid for another project's disk since that server was created, so keep
  what the delete returns and correct its bills by hand. Nothing to do on a site where the list is empty.

### Security

- **Proxmox: a write of volume rows made for one project no longer changes or removes a row of another project** (#697,
  refs #692, `internal/platform/project/cloud_writes_pve.go`, `internal/cloud/repo.go`). A volume's id names its VM's
  number (`<storage>:vm-<vmid>-disk-<n>`), and Proxmox gives a freed number to the next VM of any project. The row of
  the old VM's disk can still be on record then: a Kubernetes worker scaled away is retired by its project's sync, every
  15 minutes, not at once. Two writes found the row by the service and the volume id alone. The write of a project's
  disks after an action (a server create among them) put the new disk on the other project's row: that project read a
  volume with the writer's server name, size and node, and was billed for it, while the writer's disk had no row, no
  charge and no place in its quota. The rename that moves a volume's row to its disk's new id (an attach to another
  server, a retype) deleted the other project's row with no history record. Neither gave access to the other project's
  disk: every volume operation looks the VM up in the caller's own pool. Same code in `v0.13.0` and `v0.14.0`. Both
  writes now compare the project and leave a row of another project as it is, with a warning in the log that names the
  id, both projects and the row (`the id is held by a row of another project`, the same text from both). Each compares
  on the row it reads in its own transaction, under the lock of the id, so a row committed while the write is on its way
  is found too. The tenant's own action still succeeds, and its answer names nothing of the other project. What becomes
  of the disk whose id is taken: it has no row (not listed, not billed, not counted) until the other project's sync has
  retired the stale row and its own project's next sync has inserted one: two runs of the 15 minute sync, and longer
  while the other project's sync cannot prove its VM gone (one of its VMs locked by a backup, a node down). Before, it
  had no row for the life of the server. After a rename that was not made, the volume's old row is archived by the
  action itself (an attach to another server and a retype both end with a reconcile of the project's volume rows) and
  the volume gets a new one the same way, without its label and with a new creation date. The stale row is not removed
  on the spot: that would be a write on another project's row. No API answer changes status or shape.
  *Test.* `TestVolumeRowWritesStayInTheirProject` (`test/integration/volume_rows_project_test.go`; router, fake Proxmox,
  PostgreSQL) seeds a row of another project under the id a write is about to use: the row keeps its id, project, data
  and dates through a `DETACH` and through an `ATTACH` to another server, both answer 200, and after the two syncs the
  writer has its row. Without the fix the first case reads the writer's disk on the other project's row and the second
  finds that row deleted. Two more cases: the other project's row is committed while the write waits for the lock of its
  id (that row is left as it was, and the writer's row carries no label of it), and a `RETYPE` whose row cannot follow
  (the other project's row is left, and the volume's old row is archived once in that request). Without the fix they
  fail as the first and the second do. A last case runs the two queries of `docs/billing.md` on a row written onto
  before, and `TestForeignVolumeRowQueriesNeedAKnownUUID` holds that neither query matches a pair of rows whose UUID
  is not stored or differs.
