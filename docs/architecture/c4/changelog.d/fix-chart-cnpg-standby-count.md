## 2026-12-31: Check required local standby counts before rendering the portal database

**What changed:** Helm checks the merged CloudNativePG instance and standby counts for required synchronous replication without external standby names.

**Why:** One instance is the primary. Counting it as a standby can leave writes waiting indefinitely after an upgrade.

**Diagrams updated:** none. The check does not change the database topology or replication policy.
