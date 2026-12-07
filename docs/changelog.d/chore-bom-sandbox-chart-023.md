### Fixed

- **Image adoption on a platform with placement `shared` now reaches the platform: the BOM pins sandbox chart 0.2.3**
  (#792, #788, `deploy/platform/platform-bom.yaml`). Component `sandbox` goes from `proxcloud-sandbox` 0.2.2 to 0.2.3, by
  the digest its tag `proxcloud-sandbox-v0.2.3` published
  (`sha256:baf084e834e57cef42be99e26b92ba43acd3f3d9d2dfe12275bec60b1a5c15b5`), with
  `upgradeFrom: ["0.1.0", "0.2.1", "0.2.2"]`. Chart 0.2.3 holds the fix of #788, and a chart reaches a platform only
  through the BOM that pins it.
  - **The upgrade plan from 0.14.2.** The release, record only, and, where a run built sandboxes, `workload/sandbox`
    0.2.2 to 0.2.3 (class `chart`, stage `workload-platform`; wave 4 with `shared`, the add-on's version of
    `pc-sandbox` with `separate`). A platform without sandboxes plans the release alone
    (`internal/platformlife/testdata/upgrade/0.14.2-to-0.14.3-sandbox-*`). Every kept BOM from `0.13.0-rc.2` on pins
    0.2.2 and gets the same row; from `0.13.0-rc.1` (0.2.1) and `0.12.0` (0.1.0) the row now ends at 0.2.3.
  - **What the apply changes.** With `shared`, ArgoCD creates the Role `proxcloud-sandbox-prepull` (`list` on `pods`
    of `sandbox-system`, no other rule) and its RoleBinding to the portal's identity; every other object of the chart
    is unchanged, so no pod restarts and no sandbox ends. With `separate` both versions render the same objects
    (`TestSandboxChartMoveFromTheReleaseAddsOnlyThePrepullRead`, on the two charts as published).
  - **After it.** With the scheduler enabled and `imageAdoption` set to `on`, `sandboxTemplateAdopt` can read
    prepull pods again. The job checks every five minutes and adopts a new image only after the prepull pods on
    every Ready node have pulled it. The schedule is not a deadline for image pulls or adoption.
