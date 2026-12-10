### Upgrade notes

- **The platform BOM pins sandbox chart 0.2.4 and tenant cluster chart 0.1.21** (#848, refs #665, refs #824,
  `deploy/platform/platform-bom.yaml`). Component `sandbox` moves to `proxcloud-sandbox` 0.2.4 by the digest its tag
  `proxcloud-sandbox-v0.2.4` published (`sha256:66e36fa6968c77a0be743b3b09a9674f3656417581434f2066945ee819d71f4b`),
  with `upgradeFrom: ["0.1.0", "0.2.1", "0.2.2", "0.2.3"]`. `tenantCharts.kubernetes` moves to
  `proxmox-kamaji-cluster` 0.1.21 (`sha256:0ff5d7e9efc2b84b5949d84397d2f8f75d5724ba561279532e3b7c77d550ebac`). A chart
  reaches a platform only through the BOM that pins it, so this pin is what brings the exec-timeout kill to
  chart-managed sandbox nodes and the Gateway API carrier fix to new tenant clusters.
  - **The upgrade plan.** Every platform gets the release row and `tenantCharts.kubernetes` (record only: the run
    writes the chart on the Kubernetes provider for new clusters; an existing tenant cluster, and a `pc-sandbox`
    already built, keeps its chart). Where a run built sandboxes it also gets `workload/sandbox` to 0.2.4 (class
    `chart`; wave 4 with placement `shared`, the add-on's version of `pc-sandbox` with `separate`), from 0.2.2 (0.13.0-rc.2
    to 0.14.2), 0.2.3 (0.14.3), 0.2.1 (0.13.0-rc.1) or 0.1.0 (0.12.0). The plans from 0.14.3 are files to review
    (`internal/platformlife/testdata/upgrade/0.14.3-to-0.15.0-sandbox-*`).
  - **What the apply changes.** The DaemonSet `node-setup` gets the new runtime image and rolls one node at a time
    (`maxUnavailable: 1`) with the same script and containerd config; containerd is not restarted and running
    sandboxes stay. From 0.2.2 the Role and RoleBinding `proxcloud-sandbox-prepull` of 0.2.3 are added (mode `shared`).
    From 0.2.1 and 0.1.0 `sandbox-proxy` is replaced one replica at a time as well, and a connection open through a
    replaced replica is cut once (`TestSandboxChartMoveFrom022And023ChangesOnlyTheRuntime` and the move tests before
    it, on the charts as published).
  - **After it.** A sandbox that already asked its runtime whether it kills a timed-out command keeps that answer
    (`proxcloud.io/exec-kill`) until it ends: the kill starts with sandboxes that run their first command after their
    node has the new runtime ([managed-sandbox.md §3.1](docs/managed-sandbox.md#31-the-native-api)). Not run on a
    cluster.
