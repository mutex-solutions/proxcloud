## 2026-12-01: the Proxmox state sampler reads each VM once a pass (one table row)

**What changed:** no container, component or relation. `samplePVE` (`internal/cloud/syncjob/pve_meter.go`) runs its
pass under `pve.WithPassReads`: within the pass, `inventoryRead` (`internal/cloud/pve/vm_inventory.go`) answers a VM's
config, its pending list and an `/access/permissions` path from the first read. The census reads (VM page, pool,
`/nodes`, `/cluster/status`, the ACL tree, `/cluster/nextid`) are not kept, so every proof still reads them.
`ProveVMAndAddressUnused`, which frees an address, drops the pass's answers and reads every config before and after.
The 15-minute sync does not use it.

**Why:** a site's check of 2026-12-01 (finding 2): about 80 GETs a minute for three tenant VMs, because the SERVER and
IMAGE inventories and the incident observation of one pass each read and re-proved every VM (six times each).

**Diagrams updated:** `c3-components.md`, the row "Proxmox state sampler". No element or relation is added.
