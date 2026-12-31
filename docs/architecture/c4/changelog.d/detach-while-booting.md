## 2026-12-31: A change that a running server did not take is taken back

A holder operation whose task has ended while Proxmox keeps its config change as a pending one settles by itself: the portal reverts that change, bound to the recorded UUID, disk and config digest, reads the disks back and settles the row as `FAILED`. The request, the sync, the next action and the administrator's poll all do so. This is the one mutation that recovery can send. An operation whose outcome is unknown stays held as before.

**Diagrams updated:** None. Updated the holder operation table in `c4-code.md`.
