## 2026-12-31: bill rented physical servers from their own records

**What changed:** A `BAREMETAL_SERVER` row is written in the transaction of a verified delivery and archived in that of the first authorized return. `BaremetalProvider` rates it as an `instance` with `is_bareMetal` true. The write-off of a stale Proxmox provider leaves these lines out, and an archived row wins over a live one read before it.

**Why:** Proxmox does not see a physical server, so its metering must neither start, end nor stop the charge of a rental. A repeated checkpoint must not charge twice.

**Diagrams updated:** None. Updated the component and code views.
