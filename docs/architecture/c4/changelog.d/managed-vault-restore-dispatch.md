## 2026-12-31: Single-dispatch Vault recovery cases

**What changed:** After source verification and before the isolated restore POST, Vault consumes a single permit in its independent recovery case. The case records the target volume and snapshot digests; the portal checkpoint alone is insufficient.

**Why:** A portal rollback can otherwise erase the indication that a restore already ran. An older case or an uncertain dispatch keeps its hold; neither can authorize a repeat or reopen access.

**Diagrams updated:** none. Updated the continuity and recovery procedures.
