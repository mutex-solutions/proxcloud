## 2026-12-29: Preview three-host settings for the portal chart

**What changed:** The chart accepts CloudNativePG replication, placement, update and instance settings, plus rollout settings and disruption budgets for each Deployment. `values-ha.yaml` spreads three copies of each workload across hosts and requires one synchronous standby. The CSI gateway can add names and addresses to its server certificate alone.

**Why:** A rollout on three occupied hosts needs room to replace one pod at a time. A gateway move needs both addresses to work while existing controllers still trust the original CA. Neither change applies by default.

**Diagrams updated:** none. The preview changes replica placement, not components or trust boundaries.
