## 2026-12-31: Holder operations compare tags as Proxmox stores them

The read back of a holder's config change compares the VM's tags without order and letter case, because Proxmox sorts them when it stores them. Before, the carrier of a cross-node attach never settled on a default Proxmox and its open row blocked the project. Recovery can also settle a config change whose task log Proxmox has removed: the row is at least 15 minutes old, the node runs no task on the VM, and the config read back shows the result. Template updates use the same tag comparison (`pve.SameTags`).

**Diagrams updated:** None.
