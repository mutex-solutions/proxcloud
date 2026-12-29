## 2026-12-29: Durable server rebuilds

**What changed:** A server worker claims Proxmox rebuilds from the durable queue and records each task and disk change in a fenced journal. A dead run's claim on the provider's seed writes is taken over by the next run of the same rebuild. The operator's migrate asks the project handler whether the server is being rebuilt. The API keeps the accepted response shape and reports progress without changing the inventory's billable state.

**Why:** Losing the API process between detach and reassign could leave a server unable to boot. The worker can now observe the swap or restore the original disk and boot order.

**Diagrams updated:** `c3-components.md` and `c4-code.md`, project cloud handlers and volume safety tables.
