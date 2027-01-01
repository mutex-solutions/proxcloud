## 2026-12-31: platform chart 0.1.12 in the platform BOM

**What changed**
- The platform BOM pins `proxcloud-platform` 0.1.12 for `capi`, `capi-tenant` and `platform`. The upgrade changes one ClusterRole and restarts nothing.

**Why**
- The portal may patch KamajiControlPlanes on a managed platform only through this chart. Without the right, Cluster API does not reach customer clusters with Allowed API CIDRs there.

**Diagrams updated:** none. The connections stay the same. Updated the chart's description in `c2-containers.md`.
