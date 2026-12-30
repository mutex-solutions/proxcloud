## 2026-12-30: registered database deletion acceptance

**What changed:** Registered rows retain their deletion intent and billing snapshot. A conditional Kubernetes finalizer keeps the original deletion timestamp readable until committed. Maintenance resumes from live rows.

**Why:** Provider acceptance ends billing even when the caller loses the response or cleanup takes longer.

**C4 updated:** `c4-code.md`; same provider and PostgreSQL stores. Requires all writers to support registered deletes.
