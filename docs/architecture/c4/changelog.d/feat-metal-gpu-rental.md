## 2026-12-31: GPU quota of physical servers

**What changed:** an order of a machine class with GPUs takes the project-wide GPU quota lock before the network lock, and keeps it until its lease is committed. The quota adds the cards of all leases that have not ended and have no row in the inventory of the project. A delivered server counts by its row.

**Why the lease is the claim:** a separate hold would have to be handed over at the delivery, come back at the return and survive a quarantine. The lease already lasts exactly that long, and the inventory of a leased machine cannot change. Nothing expires and nothing has to be released.

**Which machine:** the class of the site file names model, count and optionally a profile. The query that locks a free machine also checks its recorded cards, the last observed cards and the newest comparison. The row, and so the bill, takes model and count from the machine, not from the site file.

**Boundary:** one GPU model per machine. Operator leases and cluster workers still refuse machines with recorded GPUs.

**Diagrams updated:** component catalog (`c3-components.md`).
