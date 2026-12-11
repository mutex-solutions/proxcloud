## 2026-12-11: the platform BOM pins sandbox chart 0.2.5 (#877, no new element)

**What changed:** no component, container, route or relation. `deploy/platform/platform-bom.yaml` pins
`proxcloud-sandbox` 0.2.5 (`upgradeFrom` 0.1.0, 0.2.1, 0.2.2, 0.2.3, 0.2.4) by the digest its tag published.

**Why:** the sandbox-proxy and runtime built with Go 1.27.5 and `golang.org/x/net` v0.64.0 are in the chart, and a
chart reaches a platform only through the BOM that pins it.

**Diagrams updated:** `c2-containers.md`: the chart label names 0.2.5, and the row of `proxcloud-sandbox` says 0.2.4 is
pinned by the BOM of 0.15.0-rc.1 and 0.2.5 by the BOM of `main`.
