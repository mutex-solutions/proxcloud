## 2026-12-31: Verified site ISO catalog imports

**What changed:** The admin API lists reviewed releases and admits one ownerless ISO import per provider and release. It reuses the project ISO staging budget, provider upload lock and copy journal, and verifies the publisher's signature and pinned hashes before writing to Proxmox. Customer lists and claims still require exact-artifact licence acknowledgement.

**Why:** Operators can fetch an official installer without trusting a request-supplied source or publishing unverified media. A lost response returns the original operation instead of replaying a storage write. A manager can clear a failed journal after staging is released and any attempted copy is verified absent on the original backing.

**Diagrams updated:** C3 Proxmox provider components table.
