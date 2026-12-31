## 2026-12-31: Customer ISO settings, readiness checks and storage preparation

**What changed:** The admin console edits `config.media` and opens the `server-media` offer through its own route with the licence confirmation. The connection test of a saved provider has read-only rows for hardware qualification, boot storage, staging, each ISO source and files that the import journal does not name. Installer stage 10 can make the ISO-only directory storage of one node: permissions and fences first, then the storage. A seed inventory token may hold audit rights on that storage.

**Why:** Operators could set this up only through the API, and an open offer did not say why no source or installation was available. The fence of the seed inventory token contradicted the seed inventory, which must read every storage permission path.

**Diagrams updated:** C3 Proxmox provider components table.
