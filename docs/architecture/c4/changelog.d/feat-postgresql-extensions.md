## 2026-12-29: PostgreSQL extensions by logical database

**What changed:** The customer console and project API read PostgreSQL's live extension catalog over the same verified TLS connection as the system image check. Enable installs only named prerequisites in the same transaction. Disable uses `RESTRICT`. Changes share a cluster lock with restarts and upgrades and return the catalog after the commit.

**Why:** An extension belongs to one logical database. Reading it from PostgreSQL includes changes made with SQL and avoids a separate version list, a chart change or a restart. The Application revision alone cannot prevent a concurrent restart during a SQL change.

**Diagrams updated:** none; `c3-components.md` describes PostgreSQL extensions next to DBaaS.
