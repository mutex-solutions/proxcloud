## 2026-12-27: Hand a staged VM to its project

**What changed**
- Operators can give a ready copy a name, CPU flavor and private network. Go live starts it in staging unless the operator chooses a stopped handover. If the guest is off and a start is still unconfirmed, the copy stays in staging.
- One checkpoint transfers quota to the server and disk rows. The worker checks the project again at the pool move. Billing waits for ownership confirmation, then uses the original row times, even if the customer deletes the server before the worker returns.
- A reused VM number does not carry over the previous server's outbound policy.
- A refused move or a mismatch in the pools, VM identity or staged configuration stops handover without a charge. If the provider does not answer, the worker checks ownership again. Other servers keep their normal billing even if the staging node goes offline.

**Why**
- A restart must not allocate a second address, bill for copying disks or undo a customer's stop.

**Diagrams updated:** `c4-code.md` describes the handover. No new container.

**Not verified:** a live Proxmox handover.
