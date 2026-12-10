### Fixed

- **New tenant clusters with NGINX Gateway Fabric sync: the BOM pins cluster chart 0.1.21** (refs #824,
  `deploy/platform/platform-bom.yaml`). `tenantCharts.kubernetes` goes from `proxmox-kamaji-cluster` 0.1.20 to 0.1.21,
  by the digest its tag `proxmox-kamaji-cluster-v0.1.21` published
  (`sha256:0ff5d7e9efc2b84b5949d84397d2f8f75d5724ba561279532e3b7c77d550ebac`). The upgrade plan has one more row,
  `tenantCharts.kubernetes`, record only: the run writes the chart on the Kubernetes provider, new tenant clusters and
  a new `pc-sandbox` get it, and an existing cluster keeps its chart until its own chart upgrade. Not run on a lab.
- **Managed sandboxes kill a command at its exec timeout: the BOM pins sandbox chart 0.2.4** (refs #665,
  `deploy/platform/platform-bom.yaml`). Component `sandbox` goes from `proxcloud-sandbox` 0.2.2 to 0.2.4, by the digest
  its tag `proxcloud-sandbox-v0.2.4` published
  (`sha256:66e36fa6968c77a0be743b3b09a9674f3656417581434f2066945ee819d71f4b`), with
  `upgradeFrom: ["0.1.0", "0.2.1", "0.2.2", "0.2.3"]`.
  - **The upgrade plan.** Where a run built sandboxes, `workload/sandbox` to 0.2.4 (class `chart`, stage
    `workload-platform`; wave 4 with `shared`, the add-on's version of `pc-sandbox` with `separate`); without
    sandboxes no row. From every kept BOM up to 0.14.2 the plan also has the tenant chart row above.
  - **What the apply changes.** node-setup's init container `sandbox-runtime` takes the new runtime image and nothing
    else of node-setup changes, so the DaemonSet rolls one node at a time with the same script and containerd config.
    From 0.2.3 (a platform of 0.14.3) that is the whole move and sandbox-proxy is not touched; from 0.2.2 ArgoCD also
    creates the Role and RoleBinding `proxcloud-sandbox-prepull` of 0.2.3 (mode `shared`); from 0.1.0 and 0.2.1
    sandbox-proxy is replaced as before (`TestSandboxChartMoveFromTheReleaseKeepsTheProxy`,
    `TestSandboxChartMoveReplacesOnlyTheProxy`, `TestSandboxChartMoveFromTheCandidateChangesOnlyTheProxyImage`, on the
    charts as published). Not run on a lab.
