## 2026-12-31: PostgreSQL extension offers follow live SQL access

**What changed:** Extension inventory and query-statistics sampling share the writer-side native-function and privilege checks. Inventory projects readiness separately from cluster configuration and restricts logical database choices to the current login's connectable databases.

**Why:** An opted-in cluster can be healthy before the extension's SQL objects are ready, or the current login may lack access. The console should not offer an action based on saved configuration alone. No new role, plugin, chart, or background probe is added.
