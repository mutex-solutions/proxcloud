## 2026-12-29: portal database backup to S3

**What changed:** The portal's CloudNativePG cluster can archive WAL and take scheduled physical base backups using the pinned Barman Cloud plugin and an operator-provided S3 bucket. The documented restore goes into a separate cluster and is checked with SQL only, with no API running.

**Why:** Database replicas do not protect against lost infrastructure or bad writes replicated to every copy. Restoring the portal also requires its original encryption key, which is not in PostgreSQL.

**Diagrams updated:** C2a, management cluster.
