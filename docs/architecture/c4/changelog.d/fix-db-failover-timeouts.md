## 2026-12-29: an optional limit on a silent database server

**What changed:** The primary PostgreSQL pool and its lock pools take `PROXCLOUD_DB_PEER_TIMEOUT`: TCP keepalive, `TCP_USER_TIMEOUT`, and shorter bounds for a connect and an idle check. Off by default; nothing changes for a site that does not set it.

**Why:** A primary that loses power closes no connection. The API then waited on kernel retries for minutes after the standby had taken over.

**Diagrams updated:** None.
