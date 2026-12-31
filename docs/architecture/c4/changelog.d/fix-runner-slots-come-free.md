## 2026-12-31: GitHub runner slots come free

**What changed**
- A runner VM takes its number under the provider's lock of server creates, and its slot stores when the clone was asked for. A clone that Proxmox refused, or that left no VM, number, volume or running task after ten minutes, gives the slot back. `DELETE /admin/runners/slots/{id}` releases a slot whose VM was never seen, on the word of an operator, without a change in Proxmox.
- A VM that cannot be checked holds only its own slot, not the pass of its pool. The removal of an idle runner is asked for again while GitHub lists the same runner ID as not busy.

**Why**
- A lost or refused request held a slot, and with it the pool, its quota and the project's deletion, without an end.

**Diagrams updated:** none.
