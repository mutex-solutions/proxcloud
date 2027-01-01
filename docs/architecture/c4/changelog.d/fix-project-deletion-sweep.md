## 2026-12-31: Serialize project deletion sweeps across replicas

**What changed:** Scheduled and manual runs take the same renewable lease, `project-deletion-sweep`, before reading due projects. Losing it cancels the sweep. A project is claimed only if its deletion time is still the one the sweep selected. The sweep checks for new work every 30 seconds while a slot is free. The management trigger requires an operator session with `admin:project:delete`.

**Why:** A network change can finish after the scheduler lease expires. The sweep lease is renewed until the last worker returns and survives a database restart, so another replica cannot start the same teardown. A project whose deletion was cancelled and scheduled again keeps its new grace period.

**Diagrams updated:** [Cross-replica critical sections](c4-code.md#cross-replica-critical-sections).
