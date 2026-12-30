## 2026-12-30: PostgreSQL manual cache warming

**What changed:** DBaaS checks the stock PostgreSQL image, rollout state, writer profile and package version before permitting new `pg_prewarm` installs. The console separates per-database installation from startup behavior. Existing SQL installations remain visible and use the existing ownership and dependency checks for removal.

**Why:** The stock-container probe verified manual warming without preload. It did not qualify automatic warming or a new operator configuration. The remaining audit, scheduler and ImageVolume acceptance gates are documented without changing chart or image pins.

**Diagrams updated:** None. The feature uses the existing Extensions action and CNPG cluster inspection paths.
