## 2026-12-31: Finished jobs of all kinds leave the queue

**What changed:** The maintenance job `jobCleanup` also deletes succeeded jobs of the external kinds, 7 days after they ended, in the same batches as the charges. `templateupdate.sandbox/v1` is left out, and dead jobs stay. A new kind is added to the list in `internal/durablejobs` or named as kept in its test.

**Why:** These rows were never deleted and outlived the projects they belonged to. Their results are in records of their own, and a reader takes a missing job for an ended one. Only the check whether a sandbox image is free needs the finished job.

**Diagrams updated:** none. The same API uses the same database.
