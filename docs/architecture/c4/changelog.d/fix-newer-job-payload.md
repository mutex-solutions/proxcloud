## 2026-12-29: Durable jobs during rolling upgrades

**What changed:** Workers distinguish a newer payload version or unknown field from invalid data. They return the job to the queue under its lease without spending an attempt or changing any receipts. The retry delay grows with the lease epoch up to five minutes. After 24 hours from creation, a worker that still cannot read the payload ends the job with `newer_worker_timeout`. File imports run their normal cancellation steps and certificate orders close before the job ends, so a retry can start fresh.

**Why:** Old and new API pods share a queue during a rollout. An older worker could permanently fail a valid job written by a newer pod before that pod could claim it.

**Diagrams updated:** none.
