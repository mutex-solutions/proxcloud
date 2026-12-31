## 2026-12-31: a fence over all Metal writes after a restored database

**What changed:** One row, `metal_fence`, stands before every step of the machine job, every pass over a port, every deletion of a port VM and the binding of a worker. The portal keeps a changing mark in it and in the engine's database (the free field of a chassis record that has no machines). The row also names the PostgreSQL server and timeline it was written on. A mark that the other side does not have closes the fence. Another server alone closes it only where there is no engine to ask; with one, a failover passes. A process compares the marks before its first change, and again when the row is older than the one it compared last: a data directory that was put back on the same server shows only there.

**Why:** A comparison of records finds a missing or foreign assignment, but not a saved step that is older than the machine's state: such a step would switch off a delivered rental. A mark that only moves forward shows the restore itself, on either side, and a second portal on a copy of the database.

**While it is closed:** new orders, power requests, corrections of an identity and write-offs of a machine are refused. The ledger takes returns, releases and adoptions, and the work waits with its step's time stopped. Only an adoption that began after the closing runs. Lines of rentals are not eligible and keep their billing watermark, so the time of the billing month in which it is opened is charged afterwards. Earlier months are not.

**Boundary:** the operator opens it, after the engine's records agree. Differences at the ports are shown and do not keep it closed. A restore to within the last few minutes, or of both databases to the same moment, is not seen.

**Diagrams updated:** component catalog (`c3-components.md`).
