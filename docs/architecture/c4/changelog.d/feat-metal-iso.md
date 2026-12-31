## 2026-12-31: Rented servers from a customer's own ISO

**What changed:** an order can name the image `iso`. It holds machine and address first, because the answer file needs them. The installation starts when the customer sends the ISO. Two parts share the work: the project API holds the checked file in staging and serves it by token, and the machine job inserts it, starts it once, waits for the finish call, ejects it, starts the disk and has the engine adopt the machine.

**Why the engine never installs:** an engine that knows an ISO as its way to boot a machine can start it again after a restart and wipe a delivered server. So its record stays manageable until the installed system has answered from its address, and is then adopted without a write.

**Why no token is stored:** a token is derived from the lease and checked against the step of the running job. A cancelled, failed or finished installation has revoked it in the same transaction, and a restart has nothing to clean up.

**Boundary:** no console, no GPU machine, and no proof that anybody can log in. The pinned Ironic release makes a copy of the ISO of its own and does not delete it.

**Diagrams updated:** component catalog (`c3-components.md`).
