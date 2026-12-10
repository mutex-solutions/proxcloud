## 2026-12-10: the platform BOM pins sandbox chart 0.2.4 and tenant cluster chart 0.1.21 (#848, no new element)

**What changed:** no component, container, route or relation. `deploy/platform/platform-bom.yaml` pins
`proxcloud-sandbox` 0.2.4 (`upgradeFrom` 0.1.0, 0.2.1, 0.2.2, 0.2.3) and `tenantCharts.kubernetes`
`proxmox-kamaji-cluster` 0.1.21, each by the digest its tag published.

**Why:** the runtime that kills a timed-out exec (#665) and the Gateway API carrier sync (#824) are in the charts, and
a chart reaches a platform only through the BOM that pins it.

**Diagrams updated:** `c2-containers.md`: the chart label names 0.2.4, and the rows of `proxcloud-sandbox` and
`proxmox-kamaji-cluster` say 0.2.4 and 0.1.21 are pinned by the BOM of `main`.
