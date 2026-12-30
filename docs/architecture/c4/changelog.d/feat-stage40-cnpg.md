## 2026-12-30: Gate portal replicas on a live CNPG quorum

**What changed:** The Stage 40 preview spreads the two management database controllers with an installer-owned disruption budget. The database stage grows two streaming standbys before requiring synchronous replication. Stage 40 reads the Cluster, Pods, FailoverQuorum and PostgreSQL settings on the selected management host before enabling portal replicas. Rollback releases synchronous replication before reducing instances.

**Why:** Argo's desired configuration cannot show which pods are streaming, whether PostgreSQL uses the requested connection limit, or whether a promotion quorum exists. The installer must not silently scale down while a VIP or synchronous policy still depends on those instances.

**Diagrams updated:** none. The installer checks existing management components without adding another controller or endpoint.
