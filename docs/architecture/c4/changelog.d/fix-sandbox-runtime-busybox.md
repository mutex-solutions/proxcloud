## 2026-12-31: Sandbox chart 0.3.2 with a newer runtime image

**What changed:** The chart `proxcloud-sandbox` 0.3.2 pins the runtime build of `main` `a77da904` and agent-sandbox v1.0.13. The upgrade plan names what a move to it restarts: from 0.3.0 the `node-setup` pods, one machine at a time, and the controller.

**Why:** The build in 0.2.5 to 0.3.1 has six findings of high severity in Alpine's busybox packages, all with a fix.

**Diagrams updated:** none. See the chart's row in `c2-containers.md`.
