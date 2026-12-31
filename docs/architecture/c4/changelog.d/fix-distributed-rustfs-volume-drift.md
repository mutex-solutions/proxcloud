## 2026-12-31: distributed RustFS storage drift check

**What changed:** Preflight and the managed-platform run use the same read-only binding check. It checks the recorded operation, exact claim template and live PVC/PV references. Each installed RustFS StatefulSet needs four bound `std` drives pinned to four configured Proxmox hosts; unexpected StatefulSet deletion or claim-retention settings also stop reapply.

**Why:** Startup can legitimately begin without claims; reapplying an installed store must not mistake missing or shared storage for startup. These checks do not repair or delete volumes and cannot replace independent backups or live failover verification.

**Diagrams updated:** none.
