## 2026-12-31: GPU holds of failed cluster creates are released

**What changed:** The end of a cluster create, the release job of a deleted cluster and the new maintenance job `gpuQuotaHolds` settle the GPU holds of a cluster's create with one check of its Application (`settleClusterClaims`). No Application releases them; a row together with an Application hands them to the live values. A cluster row without the create's generation no longer fails the quota read.

**Why:** A hold marked before the Application write had no end when the write failed, and a cluster that the sync found after a lost answer blocked every GPU request of the project.

**Diagrams updated:** none; `c3-components.md`, GPU quota creation claims, and `c2-containers.md`, scheduler.
