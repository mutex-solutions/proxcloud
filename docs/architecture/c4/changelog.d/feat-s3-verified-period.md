## 2026-12-30: Opt-in verified S3 period posting

**What changed:** Two independently pinned evidence authorities attest to a managed provider's closed UTC-month event set. `s3-meter` verifies against the local gateway ledger and records a period projection in PostgreSQL. A separate operator action posts to the existing native bill under its profile lock and a provider/month/payer receipt, using only a tariff fingerprint authorized before the month.

**Why:** Aggregate counters cannot establish ownership or payload egress. Rate approval, sealing, and posting are distinct operations; no tenant input path, new invoice issuer or recurring charge is added.

**Diagrams updated:** None. Evidence producers are external operator prerequisites; the request path and deployment topology are unchanged.
