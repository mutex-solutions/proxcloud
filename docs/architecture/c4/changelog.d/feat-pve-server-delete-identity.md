## 2026-12-31: Bind guarded deletion to the observed Proxmox server

**What changed:** The project DELETE handler can compare the planned service and VM UUID with the owned row before invoking the existing backup and live VM checks. The optional precondition does not allow a volume cascade.

**Why:** The row and the current VM could agree with each other while disagreeing with the earlier plan. The added comparison does not change locking, provider permissions or the ordinary deletion path.
