## 2026-12-29: drain Kubernetes workers from Service pools

**What changed:** The load balancer controller sends optional drain hints on the existing gateway call when a worker is cordoned. The portal checks Machine deletion timestamps with its existing access and narrows each pool only if another eligible worker is Ready. Local traffic also needs a ready endpoint on that worker. The narrowing ends 90 seconds after the controller's last call, and the controller watches EndpointSlices while a worker drains.

**Why:** Cluster API stops the VM before it deletes the Node. Waiting for Node deletion could send new connections to a stopped VM. The time limit and the watch keep a silent controller, or a lost local endpoint, from leaving a pool with no working member. See #1508.

**Diagrams updated:** none.
