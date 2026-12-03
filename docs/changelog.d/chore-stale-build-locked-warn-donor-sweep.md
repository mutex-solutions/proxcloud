### Fixed

- **Proxmox: the stale build sweep takes a rebuild's disk donor that was left, and reports a stale build that
  stays locked** (#640, refs #583, `internal/cloud/pve/building.go`, `internal/cloud/pve/write.go`). A rebuild whose donor
  clone could not be confirmed stopped left the donor VM (`pc-img-build-rebuild-<server>`, a full copy of the image's
  disk) in the project's pool, and nothing removed it. The donor's name now carries the time the rebuild began
  (`pc-img-build-rebuild-<unix>-<server>`), and `RemoveStaleBuilds`, at the start of each project's services sync,
  destroys an unlocked donor of the pool older than 25 minutes, with a WARN line. A build or donor past that age that
  is still locked is left as before, and now gets a WARN line on every sync, since only an operator can clear a lock
  a dead task left (`qm unlock`). A donor named before this change has no time in its name and is left. Since the
  sweep now destroys a VM by a donor's name, server create and rename, image create and image import answer 400
  ("This name is reserved") for a name under `pc-img-build-` and for one that would read as a donor's under that
  prefix (`rebuild-<unix>-...`), as they already did for a build name (`pve.ReservedName`,
  `internal/platform/project/cloud_writes_pve.go`, `internal/platform/project/imageimport_pve.go`). Before, a tenant
  could name or rename a server so: the sync and the sampler then took it for no server, so it was not billed, and
  under this change the sweep would have destroyed it without freeing its addresses. Checked with a fake Proxmox API
  (`TestRemoveStaleBuildsTakesOldDonors`, `TestRemoveStaleBuildsLogsALockedLeftover`, `TestRebuildServer`) and
  `TestVMNameErr`, `TestValidateImageImport`, which fail on the previous `main`. Not verified on a lab.
