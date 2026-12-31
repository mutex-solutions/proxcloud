## 2026-12-31: Registry chart 0.3.2 with a newer front image

**What changed:** The chart `proxcloud-registry` 0.3.2 pins the `proxcloud-sandbox-proxy` build of `72e78fcc`, whose sources are those of `main` `09eaad6e`, for the front and the mirror worker. Nothing else in the chart changes. A move to it restarts the single registry pod and, where mirrors are on, the mirror worker.

**Why:** The limit on slow mirror sources reaches a managed platform only through the image that the chart names.

**Diagrams updated:** none. See the chart's row in `c2-containers.md`.
