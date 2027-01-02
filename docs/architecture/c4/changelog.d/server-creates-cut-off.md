## 2026-12-31: a server create waits for its clone's task and for a server that it lost after the rename

**What changed:** The record of a server create (`pveServerBuild`) keeps the task of its clone. The next run asks that task first (`Service.RemoveStoppedClone`): it waits while the clone runs or its node is down, and names a clone that was cut off to the operator. `VMLeftError.Named` says that a create had begun to give the VM its name when it lost it. The job then keeps its record and runs again, so that `RemoveBuild` and `ResumedServer` settle the VM as after a stop of the process.

**Why:** Proxmox puts a clone into its pool only when the clone is done, and the portal's token does not see it before. A run that looked at the pool alone found nothing and cloned again. A create that lost its node after the rename failed, and the sync later gave the finished server a row of its own.

**Diagrams updated:** None. Updated the code view (the server create sequence).
