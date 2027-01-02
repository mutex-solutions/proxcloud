## 2026-12-31: volume operations settle after a failover

**What changed:** `holderWhereNow` (`internal/cloud/pve/holder_operation.go`) gives the recovery of an open holder operation the nodes on which the project's pool lists its VMs. It runs only once the recorded task has ended, or the recorded node runs no task for the VM. The SMBIOS UUID and the disks are compared as before. A type change of a volume with a stored identity whose task failed after the new disk was in the config settles by the proof of a successful one.

**Why:** HA restarts a protected server on another node and leaves it there. The readback looked only at the recorded node, so the operation stayed open and held the project.

**Diagrams updated:** None. Updated the code view.
