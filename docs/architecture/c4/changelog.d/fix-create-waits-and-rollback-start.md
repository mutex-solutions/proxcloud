## 2026-12-31: Bound the waits of a create, and finish a rollback before a start

**What changed:** `Busy` no longer counts a seed claim that a dead process left, so a build does not wait for it. `WhenFree` and the clone loop give up on a node that has not answered for 3 minutes. Before a start, a reboot or a rebuild, `pveAdmit` sets the network back that an interrupted rollback left on record (`Service.FinishRollback`). A stop keeps that part of the `startAgain` record and marks it `off`: the sync sets the network back and does not start the server.

**Why:** The create workers are shared by all locations. A power action of the customer ended the only record that could repair the network after an interrupted rollback.

**Diagrams updated:** none.
