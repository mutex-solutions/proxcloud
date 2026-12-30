## 2026-12-30: Quantify database storage shortfalls across replicas

**What changed:** The existing `databaseDisks` job sums each bound data claim's deficit against the stored per-instance size. Complete readings with a persistent shortfall add `missing_gib` to the existing `data.database.storage_shortfall` API object. The operator's Storage shortfalls view displays it. The job uses the same claim reads and freshness rules; billing is unchanged.

**Why:** The smallest volume alone does not tell an operator how much capacity is missing when different replicas expanded by different amounts. See #1319.

**Diagrams updated:** none.
