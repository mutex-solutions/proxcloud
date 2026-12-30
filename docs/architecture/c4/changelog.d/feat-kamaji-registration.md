## 2026-12-30: managed Kubernetes cluster registration

**What changed:** Optional VM-worker registration binds direct create acknowledgements to the original cluster row and protects it from generic cache retirement. Release paths consult the worker hold guard.

**Why:** A name-only match or an interrupted create cannot authorize releasing a cluster's claims.

**C4 updated:** `c4-code.md`. Existing PostgreSQL rows and application locks. No physical worker writer enabled.
