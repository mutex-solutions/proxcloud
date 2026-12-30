## 2026-12-30: Platform addresses reach the databases of disabled projects

**What changed:** The services sync writes the platform addresses to databases in one pass over the providers (`syncjob.syncPlatformAccess`), as it already did for Kubernetes clusters, and no longer in the inventory read of each enabled project (`dbaas.DatabaseSyncProvider.List`). That read writes nothing now. A sync of a single project no longer applies the addresses. Listing the providers and asking them in parallel share one project's time limit. If a write fails before the complete response arrives, the remaining writes to that provider wait until the next run. The clients of the Kubernetes and database management clusters read lists of up to 128 MiB (`kamajik8s.NewPlatform`), where they stopped at 8 MiB.

**Why:** Databases of a disabled project keep running, but the sync does not walk that project. A removed address stayed allowed there. One list for all projects is longer than one for each, and a provider that hangs must not use up the run before the projects.

**Diagrams updated:** none.
