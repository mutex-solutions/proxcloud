## 2026-12-30: PostgreSQL query statistics at creation

**What changed:** The project catalog offers query statistics for PostgreSQL 18 on a compatible chart. DBaaS stores the choice in `postgresql.queryStatistics` in the Argo CD Application and carries it to physical restores.

**Why:** CloudNativePG manages preload and SQL reconciliation through `pg_stat_statements.max`. A per-database toggle could conflict with that controller. DBaaS rejects post-create changes and incompatible image or chart changes.

**Diagrams updated:** None. This adds a setting to the existing database provisioning path.
