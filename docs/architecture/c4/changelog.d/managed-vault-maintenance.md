## 2026-12-30: Managed Vault maintenance and recovery state

**What changed:** The portal database holds the verified snapshot, export receipt, fence journal head and recovery phase. The upkeep scheduler checks due snapshots without depending on billing; transfer and recovery share the installation lock.

**Why:** An interrupted transfer must keep the previous verified copy. An uncertain restore or an unverified journal must not reopen access. No live runtime resolver is wired; the maintenance pass reports health only.

**Diagrams updated:** none. Updated the private Vault code view and the maintenance job table.
