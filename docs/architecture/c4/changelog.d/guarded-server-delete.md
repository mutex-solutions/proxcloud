## 2026-12-30: Check server backups inside Proxmox retirement

**What changed**
- The project DELETE handler can require a verified empty backup inventory for the bound VM under the provider's
  backup creation lock. This path skips archive deletion and keeps rebuild admission through server archival.
- Retained volume rows follow observed holder moves using conditional writes under the holder lease.

**Why**
- A separate list and delete can race a backup. An empty list can also reflect limited visibility or the wrong
  node's storage. An unresolved move must not be mistaken for permission to replace a volume row on retry.

**Diagrams updated:** None. Updated the server backups row in `c3-components.md` and holder operations in `c4-code.md`.
