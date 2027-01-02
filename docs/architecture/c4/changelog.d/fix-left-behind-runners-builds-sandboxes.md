## 2026-12-31: End what a lost process, number or machine leaves behind

**What changed:** `pve.runnerConfigOf` answers "absent" when the guest under a runner slot's VM number has another name and another SMBIOS UUID, or is a container, inside or outside the runner pool and on any node. `recoverPinnedBuild` ends a build that is still PREPARING or PINNED past the longest build time, counted from the new `preparedAt` of its registry operation. Sandbox pods have `restartPolicy: Never`, and the portal keeps the UID of the first ready pod in the annotation `proxcloud.io/pod-uid`; a sandbox whose pod is being removed, gone or replaced is recorded as ended.

**Why:** A VM number is unique in a cluster and a VM keeps its own, so another guest under it proves that the VM is gone. No build starts before its record says DISPATCHING, so an older record can be closed without a look at the cluster. A sandbox has its files only in its container, so one that starts again is not the same sandbox.

**Diagrams updated:** None.
