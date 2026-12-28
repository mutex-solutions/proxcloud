## 2026-12-28: registry life cycle rules and daily runs

**What changed**
- The customer API stores one versioned document per project and registry in `registry_lifecycle`. The preview uses the same decision as the scheduled job.
- Every ten minutes `registryLifecycle` looks for due projects. It saves each daily list in `registry_lifecycle_runs` and `registry_lifecycle_batches`, then checkpoints up to 50 results under the project registry lock. Policy changes cancel outstanding work. The audit records each change and one summary per run.

**Why**
- The preview and job check the registry’s live tag names before counting the newest tags. A late push report cannot give a deleted tag a place. An inventory uses one first-seen date across polls so the cutoff never splits a group of old tags with no known push order.
- A saved list keeps that cutoff fixed across interruptions for up to 24 hours. After that the job cancels the remainder and plans again. It rechecks function holds, push dates and pull notes. The front checks the digest and newer activity before removing a tag. Only Zot reclaims the untagged image, so the existing usage measurement still determines the bill.

**Diagrams updated:** none (c3-components.md, row “Container registry, life cycle”).
