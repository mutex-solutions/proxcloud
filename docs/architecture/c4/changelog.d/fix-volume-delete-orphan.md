## 2026-12-04: a server's delete marks the rows of the volumes it keeps (#675, refs #663, no new element)

**What changed:** no container, component or relation. In the project handlers
(`internal/platform/project/cloud_writes_pve.go`) the delete of a Proxmox server that keeps its data volumes marks
their `VOLUME` rows as moving (`pveMarkKept`, with the provider's seed lock held, just before
`pve.Service.RetireServer`), has each row follow its disk onto the holder (`pveFollowKept`: `ChangeExternalID`, then
the disk's fresh data) and clears the marks it set (`pveUnmarkKept`, after the follow, and deferred).
`pve.Service.RetireServer` and `KeepServerVolumes` answer the volumes they moved (`pve.KeptVolume`: the old volid,
the holder, the slot). `cloud.Repo.MarkMovingIfUnchanged` is `MarkMoving` on a condition: one statement that writes
only while the row has the mark its caller read. The follow removes a row the new volid already has only when it is
this project's `VOLUME` row made since the delete marked. Also in this pull request, with no element either: a
snapshot or a backup the server does not have answers 404 (`pve.NotFoundError`, `pveVolumeErr`).

**Why:** a volume a server's delete kept got a new row (a new id, the derived name, a new bill item, #663): the
delete archived its row and the sync inserted one for the new volid. A follow without a mark lost to the sync the
task poller runs after the delete's own tasks. A retype and an attach take no lock the delete holds, hence the
condition on the delete's mark and on its clear.

**Diagrams updated:** none. `c2-containers.md`: the volume paragraph names the delete next to the retype and the
attach.

**Not verified:** on a lab.
