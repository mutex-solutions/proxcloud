## 2026-12-30: managed database Service cleanup evidence

**What changed:** Project delete and teardown bind the original database row to the observed Application and marker. The periodic and project sweeps persist the Kubernetes Service check in the matching archive before reaping a bound marker.

**Why:** A stale sweep or a failed write must not erase the retry marker without a record of which database was checked.

**C4 updated:** `c4-code.md`. Existing PostgreSQL documents and Kubernetes markers; no new service or API level.
