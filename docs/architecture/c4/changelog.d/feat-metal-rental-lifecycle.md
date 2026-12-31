## 2026-12-31: Metal rentals through the machine job

The machine job installs a rental, hands it over, takes it back and erases it. There is still one job kind and one row per piece of work (`metal_maintenance`, now with the lease).

**Why two port VMs, one after the other:** the port VM on the service network is closed and deleted before the one on the project's network is made. No port VM ever changes its side, and each has its own address filter and rules. The port controller never touches a rental: the machine job is the only one that opens, closes and deletes its ports, and the port of the project opens behind the same checks as an operator's attach.

**Power:** the engine's saved power state is not a proof. An engine that stopped at the wrong moment holds a wrong one and enforces it. The job sends a power-off of its own, waits until the engine released the node, and only then goes on. A failed installation starts with that request.

**Delivery receipts:** the job writes the receipts of the operator workflow through a path of its own, bound to the saved engine node. An operator cannot write one for a rental, and the job needs no operator's evidence. The receipt, the job's step and the billed row commit together.

**Return and charge:** an authorized return is recorded in one short transaction that nothing but a wrong lease can refuse. Detaching a worker, a quarantine or a missing agent address delay the job, not the end of the charge.

**Lost databases:** the job compares all records of the site before a request leaves. A difference holds new requests of the whole site, because one wrong record means that the others may be old, too.

**Boundary:** no customer route, no vendor ISO, no repair of a delivered port VM.

**Diagrams updated:** component catalog (`c3-components.md`).
