## 2026-12-03: a server create compares the root disk in bytes before growing it (#636, refs #583, no new element)

**What changed:** no container, component or relation. `pve.Service.growRootDisk` (`internal/cloud/pve/write.go`),
the root disk step of `CreateServer`, reads the boot disk's size with `diskSizeBytes` and skips the grow only when
it is at least the requested GiB in bytes, as `ResizeServer` does. It used `ParseDisks`' `SizeGiB`, which rounds up.

**Why:** a template disk of `3584M` counted as 4 GiB, so a 4 GiB request was not grown and the server got 3.5 GiB
while it was reported and billed as 4 GiB. Before #583 the grow always ran.

**Diagrams updated:** none (the create-server sequence in `c4-code.md` is unchanged).
