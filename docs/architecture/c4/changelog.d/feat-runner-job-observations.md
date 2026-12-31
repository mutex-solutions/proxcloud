## 2026-12-31: observations of runner jobs and pool capacity

**What changed**
- The scale-set events store the repository, the result and the queue time on the job. Each controller pass over a busy VM takes the disk counters from the status that already proves the VM's identity and adds the difference to the job. A late first sample, missing counters or a reset make the total unknown for good.
- The site gate and the reservation name the kind of shortage (`node`, `storage`, `site`). The listener stores the one of its last pass on the pool. Pool reads add the VM counts by state.

**Why**
- A customer could see neither how a job ended nor why a job waited. The numbers are for display only: billing keeps its own evidence.

**C4 updated:** `c4-code.md` (GitHub runner admission and scale-set bridge). No containers or trust boundaries changed.
