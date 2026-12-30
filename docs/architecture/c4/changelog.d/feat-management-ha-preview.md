## 2026-12-30: Publish management addresses only after portal rollout

**What changed:** The installer validates three existing management hosts, spreads ingress and DNS after the serial k3s rollout, then derives Local VIP Services from the live ingress and private gateway. A separate management controller announces their addresses.

**Why:** Existing management addresses must stay usable during the transition. A cloud controller should not publish a virtual address before the database, portal and local endpoints are ready.

**Diagrams updated:** None. The existing portal components keep the same application and storage responsibilities; this is an opt-in deployment topology.
