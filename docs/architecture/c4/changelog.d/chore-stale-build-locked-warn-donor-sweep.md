## 2026-12-03: the stale build sweep takes rebuild donors and reports locked leftovers (#640, refs #583, no new element)

**What changed:** no container, component or relation. `pve.Service.RebuildServer` (`internal/cloud/pve/write.go`)
names its disk donor `pc-img-build-rebuild-<unix>-<server>` (`newRebuildDonorName`), the time the rebuild began, in
place of `pc-img-build-rebuild-<server>`. `pve.Service.RemoveStaleBuilds` (`internal/cloud/pve/building.go`) destroys
an unlocked donor of the project's pool older than `BuildingGrace()` as it does a build-named VM, without answering
its vmid (a donor holds no address, so the sync frees nothing and writes no audit event for it), and logs a WARN for
a build or donor past the grace that is still locked, which it leaves as before. `pve.ReservedName` is the name rule
of server create, rename and image create (`vmNameErr`) and of image import (`validateImageImport`): a name under
`pc-img-build-`, or one that would read as a donor's under it, answers 400 like a build name.

**Why:** `dropLostClone` leaves the donor when it cannot confirm the clone task stopped, and nothing swept the
`pc-img-build-` prefix, so the donor and its full disk stayed in the pool for good. A stale build whose lock outlived
its task was skipped without a line, so nobody learned that it needed `qm unlock`. A sweep that destroys by name needs
names no tenant can give: create and rename took any DNS name but a build name, so a server named like a donor would
have been destroyed with its addresses left held, and one under `pc-img-build-` was already left out of the sync and
the bill.

**Diagrams updated:** `c4-code.md`, sequence (a): the sweep's step.
