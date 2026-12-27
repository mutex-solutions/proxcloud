## 2026-12-27: seed ISO cleanup on standalone Proxmox

**What changed:** The journal identifies a standalone site by node name, address and root CA fingerprint. Backup and restore pin only the affected VMID. Sync checks the upload and proves the VM's UUID is gone using the separate reader or the portal token. It retires each old source under the seed lock and checks rights and references before removing or emptying up to four CDs.

**Why:** A standalone node has no cluster name or quorum. A VM number and a filename can be reused. A later failed read must not leave the old source active for a replacement VM or let sync erase part of a batch.

**Diagrams updated:** `c3-components.md`, seed inventory and Seed artifact safety row. No new component or grant.
