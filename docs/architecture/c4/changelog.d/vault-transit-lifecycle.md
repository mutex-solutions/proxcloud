## 2026-12-31: guard Transit version changes and key deletion

**What changed:** The project API checks the expected key version under the project lock. A dedicated child role permits two configuration fields and key deletion through the private edge. Pending deletion recovery restores protection or verifies absence without replaying the delete.

**Why:** A lost response must not leave a usable key with deletion enabled or free its quota slot while the key still exists. Version retirement needs no export or material trim.

**Diagrams updated:** None. Updated the code view.
