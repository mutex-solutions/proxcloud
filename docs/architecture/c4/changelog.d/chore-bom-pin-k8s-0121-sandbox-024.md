## 2026-12-10: the platform BOM pins cluster chart 0.1.21 and sandbox chart 0.2.4 (no new element)

**What changed:** no component, container, route or relation. `deploy/platform/platform-bom.yaml` pins
`proxmox-kamaji-cluster` 0.1.21 for new tenant clusters and a new `pc-sandbox`, and `proxcloud-sandbox` 0.2.4 with
`upgradeFrom` 0.1.0, 0.2.1, 0.2.2 and 0.2.3.

**Why:** the Gateway API carrier fix (#824) and the runtime that kills a command at its exec timeout (#665) are in the
charts, and a chart reaches a platform only through the BOM that pins it.

**Diagrams updated:** `c2-containers.md`: the sandbox chart label names 0.2.4, and the rows of both charts say they
are pinned by the BOM of `main`.
