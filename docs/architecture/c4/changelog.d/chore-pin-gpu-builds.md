## 2026-12-27: the platform pins the builds for GPU node groups (#1426)

**What changed**
- `deploy/platform/platform-bom.yaml` pins `proxmox-kamaji-cluster` 0.3.3 for new customer clusters and a new `pc-sandbox`,
  and `proxcloud-platform` 0.1.10 for `capi`, `capi-tenant` and `platform`. `pc-platform` stays on 0.2.1.
- The BOM, installer and `deploy/clusterctl/Dockerfile` pin CAPMOX `v0.9.2-pc.5`. The recipe for `v1.14.4-5` embeds that
  image in the provider manifest. The BOM still pins clusterctl `v1.14.4-4` until the new image is published.

**Why**
- The cluster chart names the cards, CAPMOX attaches them and the platform chart lets the portal check node image use.
  Existing customer clusters keep their chart. The platform cluster needs no GPU group or machine replacement.

**Diagrams updated:** none. The chart and provider versions changed, not the containers or their connections.
Updated the provider and chart descriptions in `c2-containers.md`.
