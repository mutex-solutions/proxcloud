## 2026-12-30: MariaDB LOCALES operator pilot

**What changed:** The `database-cluster` chart can render one allowlisted startup setting in the `MariaDB` resource’s `spec.myCnf` for all instances on the existing MariaDB 11.8.10 image on amd64. It is off by default and not a provider or tenant setting.

**Why:** This avoids a primary-only SQL install and keeps startup configuration in the operator’s pod template. The image contains the plugin; failover, restart, replacement and restore still need runtime verification before customers can use it.

**Diagrams updated:** None. The chart uses the existing MariaDB operator resource and configuration path.
