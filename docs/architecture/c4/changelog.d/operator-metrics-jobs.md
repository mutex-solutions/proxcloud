## 2026-12-31: Operator metrics for jobs, charges and provider metering

**What changed:** The scheduler counts the runs that held their lock, and the charge jobs count failed dispatches. The 30-second loop of `pgmetrics` also reads the durable job queue (`internal/durablejobs/metrics.go`) and the stored metering clocks of the Proxmox providers (`internal/cloud/syncjob/metrics.go`) from the primary.

**Why:** A charge, job or sampler that stops costs money before anyone notices. The readings use the queue's partial indexes, call no provider and change nothing in metering or billing. A failed reading removes its series, so an unknown value never looks like zero.

**Diagrams updated:** c3-components.md (C3d).
