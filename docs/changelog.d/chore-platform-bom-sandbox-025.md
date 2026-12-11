### Upgrade notes

- **The platform BOM pins sandbox chart 0.2.5** (#877, `deploy/platform/platform-bom.yaml`). Component `sandbox` moves
  to `proxcloud-sandbox` 0.2.5 by the digest its tag `proxcloud-sandbox-v0.2.5` published
  (`sha256:02e6d58d3941e71fc40050a81f0f810ec5292bbf6d4d0c5dc7d8a46471293b81`), with
  `upgradeFrom: ["0.1.0", "0.2.1", "0.2.2", "0.2.3", "0.2.4"]`. A chart reaches a platform only through the BOM that
  pins it, so this pin is what brings the sandbox-proxy and runtime built with Go 1.27.5 and golang.org/x/net v0.64.0
  (GO-2026-7051, GO-2026-7052) to a managed platform.
  - **The upgrade plan.** Where a run built sandboxes the row `workload/sandbox` now ends at 0.2.5 (class `chart`;
    wave 4 with placement `shared`, the add-on's version of `pc-sandbox` with `separate`), from 0.2.4 (0.15.0-rc.1),
    0.2.3 (0.14.3), 0.2.2 (0.13.0-rc.2 to 0.14.2), 0.2.1 (0.13.0-rc.1) or 0.1.0 (0.12.0).
  - **What the apply changes.** The Deployment `sandbox-proxy` gets the new image and is replaced one replica at a
    time with its drain: a connection open through a replaced replica is cut once. The DaemonSet `node-setup` gets the
    new runtime image and rolls one node at a time (`maxUnavailable: 1`) with the same script and containerd config;
    containerd is not restarted and running sandboxes stay. From 0.2.2 the Role and RoleBinding
    `proxcloud-sandbox-prepull` of 0.2.3 are added (mode `shared`), and from 0.1.0 the proxy also gets its drain
    (`TestSandboxChartMoveFrom022To024ChangesOnlyTheImages` and the move tests before it, on the charts as
    published). Not run on a cluster.
