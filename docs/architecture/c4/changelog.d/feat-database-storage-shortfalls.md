## 2026-12-28: managed database storage shortfalls

**What changed**

- `databaseDisks` records the smallest bound data volume for each database in `databaseDisk`. The customer and operator
  APIs show a persistent shortfall as `data.database.storage_shortfall`. The job uses existing read permissions.

**Why**

- The stored size can increase even when a volume cannot grow. A disk use percentage cannot show that gap, and billing
  still uses the stored size.

**Diagrams updated:** `c3-components.md` (DBaaS text).
