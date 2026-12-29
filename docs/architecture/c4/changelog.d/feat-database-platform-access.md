## 2026-12-29: Maintenance access to managed databases

**What changed:** The API resolves `config.platformAccess` on the database provider's Proxmox location. Create, restore, edits and the services sync keep customer CIDRs separate from the effective load balancer list in the ArgoCD Application. The sync updates only these values and waits for pending work. Both consoles distinguish operator settings from customer entries.

**Why:** The portal checks PostgreSQL through its writer before a system image update. A customer list for applications alone used to block that check. The location now supplies maintenance addresses without changing open databases, chart pins or pods.

**Diagrams updated:** none.
