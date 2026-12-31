## 2026-12-31: Metal worker detach

A bound machine leaves its cluster through a durable detach. The ledger row in state `leaving` is the job record: step, what it waits for, operator evidence and force. The loop of the Metal port controller carries it on.

**Why the block is in the guest of the port VM:** a certificate outlives its Node, and the Proxmox firewall lets established connections live on after a rule changed. The guest's filters see every frame, so an open connection of the kubelet ends, too. A block that is missing or no longer wanted is put right in place and is no drift.

**Why the fence comes before the Node is deleted:** a kubelet that still reaches the API could register the Node again.

**Proof of no volume in use:** the kubelet leaves out claims it cannot measure, so its answer counts only together with the pods, the Node's volumes in use and the volume attachments.

**Boundary:** the block ends with the last credential (`access_until`) or with the lease. It does not cover a copy of the certificate on another machine.

**Diagrams updated:** component catalog (`c3-components.md`).
