## 2026-12-31: PostgreSQL runtime offers by location

**What changed:** DBaaS resolves the operator's PostgreSQL 18 profile against the chart, placement and ImageVolume prerequisites. The project catalog exposes extension names and SQL versions, not the pinned images. The chart sets the pgAudit and statistics parameters in the same CloudNativePG Cluster.

**Why:** CloudNativePG owns the preloads and SQL objects. Separate SQL writes or restart triggers would compete with its reconciliation. Operators route audit events from the instance logs to their isolated sink.

**Diagrams updated:** None. The provider, chart and CloudNativePG boundaries are unchanged.
