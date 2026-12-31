## 2026-12-31: cluster chart 0.3.5 for customer clusters and the platform cluster

**What changed**
- The platform BOM pins `proxmox-kamaji-cluster` 0.3.5 as the chart of new customer clusters and as the chart of `pc-platform`, which was on 0.2.1.

**Why**
- Registry pulls without a Secret, bare metal workers and a control plane on three Proxmox nodes all need this chart. For the platform cluster 0.2.1 and 0.3.5 render the same objects, so the move replaces no machine.

**Diagrams updated:** none. The connections stay the same. Updated the chart description in `c2-containers.md`.
