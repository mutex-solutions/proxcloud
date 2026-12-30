## 2026-12-29: Durable server rebuilds

**What changed:** A server worker claims Proxmox rebuilds from the durable queue and records each task and disk change in a fenced journal. A dead run's claim on the provider's seed writes is taken over by the next run of the same rebuild. The operator's migrate asks the project handler whether the server is being rebuilt. The API keeps the accepted response shape and reports progress without changing the inventory's billable state.

**Why:** Losing the API process between detach and reassign could leave a server unable to boot. Proxmox can rename the moved volume, so the worker checks the marked donor drive against the recorded target disks. QEMU can still be stopped after HA accepted a start. Before changing disks or seeds, the worker verifies that the VM's HA stop was requested and applied, not merely that QEMU is stopped. Before restarting, it verifies that the seed matches the disk.

**Diagrams updated:** `c3-components.md` and `c4-code.md`, project cloud handlers and volume safety tables.
