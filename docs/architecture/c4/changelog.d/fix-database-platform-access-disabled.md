## 2026-12-30: Platform addresses reach the databases of disabled projects

**What changed:** The services sync writes the platform addresses to databases in one pass over the providers (`syncjob.syncPlatformAccess`), as it already did for Kubernetes clusters, and no longer in the inventory read of each enabled project (`dbaas.DatabaseSyncProvider.List`). That read writes nothing now. A sync of a single project no longer applies the addresses.

**Why:** Databases of a disabled project keep running, but the sync does not walk that project. A removed address stayed allowed there.

**Diagrams updated:** none.
