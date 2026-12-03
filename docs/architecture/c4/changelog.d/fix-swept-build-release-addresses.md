## 2026-12-03: a swept build's addresses are freed right after its destroy (#635, refs #583, no new element)

**What changed:** no container, component or relation. `pve.Service.RemoveStaleBuilds`
(`internal/cloud/pve/building.go`) takes a callback, called right after each destroy it confirmed with the vmid and
the time the destroy began, instead of answering the vmids at the end of the sweep. The services sync
(`syncjob.removeStaleBuilds`) frees the VM's addresses in that callback with the new
`PublicIPRepo.ReleaseServerBefore` (`internal/platform/project/publicip_pve.go`): the project's allocations of that
vmid made before the destroy began, on a context of its own (30 s, not ended with the sync's).

**Why:** the release ran after the whole sweep on the project's sync context, by service and vmid only. A context
that ended after a destroy (the 5-minute project bound, the run limit, the scheduler's drain at shutdown) left the
allocation held for good, flagged by the state sampler's orphan pass every minute, which then skipped the project's
floating IP rows. A vmid freed early in a long sweep could also be a new create's by the time of the release.

**Diagrams updated:** `c4-code.md`, sequence (a): the sweep's release step.
