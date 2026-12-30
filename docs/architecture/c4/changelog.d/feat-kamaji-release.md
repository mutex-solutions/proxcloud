## 2026-12-31: registered Kubernetes release receipts

**What changed:** The original row holds delete intent, acceptance and release evidence. The job and periodic sweep require scoped inventories, exact Secret ownership and worker clearance. Address release and archive share a transaction.

**Why:** Enqueue, an expired job, a partial list or an absent marker alone cannot prove release.

**C4 updated:** `c4-code.md`. Cluster creation uses a provider-independent name lock; mutations use the application lock.
The row stores retain retired names. No physical worker writer or additional default permissions.
