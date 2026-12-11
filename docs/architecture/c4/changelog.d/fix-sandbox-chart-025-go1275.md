## 2026-12-11: sandbox chart 0.2.5 pins Go 1.27.5 builds of the proxy and the runtime (no new relation)

**What changed**
- Helm chart `proxcloud-sandbox` 0.2.5: `images.proxy` and `images.runtime` are the builds of `main` `a87bff35`, built
  with Go 1.27.5 and `golang.org/x/net` v0.64.0. No container or relation is added or removed; published from
  its tag and pinned by the platform BOM.

**Why**
- 0.2.4 pins a proxy and a runtime built with Go 1.27.4 and x/net v0.63.0, which lack the fixes of GO-2026-7051 and
  GO-2026-7052; a release tag's images are not the ones the chart runs.

**Diagrams updated:** c2-containers.md (the row "Helm chart `proxcloud-sandbox`").
