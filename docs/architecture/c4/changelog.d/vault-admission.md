## 2026-12-31: Separate Vault admission from backup transfers

**What changed:** Project requests share a regional read lock and use a separate eight-session pool, leaving ordinary locks available for snapshots and other services. Receipt writers serialize separately; recovery, publication and authorization changes drain readers. A replacement API retries the exclusive serving lease on the independent mount.

**Why:** Backup progress and lateness must not interrupt verified reads, and a rolling update must not require another restart. Missing or conflicting independent evidence still closes access.

**Diagrams updated:** None. Updated the Vault code view.
