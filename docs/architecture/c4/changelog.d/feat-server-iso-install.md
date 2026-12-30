## 2026-12-30: Durable installation from project ISO media

**What changed:** The server job claims ready ISO rows transactionally, records the blank VM identity and checkpoints before publishing its name. The provider checks media on placement and before boot, including restarts after snapshot rollback and backup restore. Media changes share server admission with protection and migration.

**Why:** A lost response must not cause a second installation, destroy a named disk, or release a file still referenced by a VM. A seed CD is not customer media.

**Diagrams updated:** C3 Proxmox provider components table. S6 remains empty; no live qualification is implied.
