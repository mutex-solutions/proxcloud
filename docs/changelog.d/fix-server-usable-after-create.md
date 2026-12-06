### Fixed

- **Proxmox: an operation on a server no longer answers 404 "Server not found" in the seconds after its create** (#694,
  refs #688, `internal/cloud/pve/write.go`). `ResolveVM`, the lookup every server operation shares, refused a VM as
  still being built on its name in `/cluster/resources`, before it asked the node. Proxmox refreshes that name only with
  its status broadcast, about every 10 seconds, so after a create had answered `200` with status `ACTIVE` the list could
  still show the build name of #583: a snapshot list, a snapshot create and a server delete answered `404`, and the
  refused delete left the server running and billed. The lookup now decides on the name the node itself reports; the
  list's name is used only when the node cannot be asked (it is down, its status read fails, or its answer has no name).
  The check that the VM is in the project's pool still runs first, and a VM whose node reports a build name is still
  refused. The sync and the proof of the project's VM inventory still go by the list's name: a sync pass in those
  seconds stops at the project's `SERVER` rows and does none of its later resource types, and the next pass does them.
  Checked with a fake Proxmox API whose list lags the node (`TestResolveVMAfterACreateWhileTheListLags`; through the
  router with a real PostgreSQL `TestServerUsableWhileTheListShowsItsBuildName`, whose delete runs without the holder
  operations; and the retire as production runs it, with them, `TestFencedRetirementWhileTheListShowsTheBuildName`),
  which fail on the previous `main`, and `TestResolveVMGoesByTheListWhenTheNodeCannotBeAsked`. That the list's name
  comes from the status broadcast was read in Proxmox's source, not measured. Not verified on a lab.
- **Proxmox: a volume attached to another server, or retyped, in the seconds after a server create keeps its row**
  (#694, refs #688, `internal/platform/project/cloud_writes_pve.go`). After the disk has moved, its `VOLUME` row follows
  it to the new volid, and for that the project's disks are listed. That list fails while the VM inventory cannot be
  proved, which is the case for about 10 seconds after any server create in the project (`/cluster/resources` still
  shows the build name, the VM's config the tenant's). The follow gave up at once, the action answered `200`, and the
  next sync archived the volume's row and inserted one for the new volid: the volume lost its id, its name and its bill
  item. This was so on `main` for a move between two other servers of the project, and the entry above adds the new
  server itself as a target. The follow (`pveFollowVolume`) now waits for the list: while the proof fails for that
  reason (`pve.ErrListNameLags`, `internal/cloud/pve/vm_inventory.go`) it asks again every 2 seconds, 12 seconds at
  most, before it gives the row up. Known limits: where the list lags for longer than that, an attach or a retype that
  succeeded answers up to 12 seconds later and still loses its row; a retype that was refused, or an attach whose move
  failed, answers later by the same wait. For every other reason the inventory cannot be proved (another server of the
  project locked by a backup, a node that is down) the follow gives up at once and the row is lost, as before. Checked
  with a fake Proxmox API: through the router, the list catches up one read after the move
  (`TestVolumeActionsKeepRowsEqualDisks`, case "ATTACH to a server the list still shows under its build name keeps the
  row"), which fails without the change; and a server locked after the move, where the follow reads the list once
  (`TestAttachKeepsTheVolumeRow`). A retype takes the same follow and has no case of its own. Not verified on a lab.
