## 2026-12-05: the platform BOM pins platform chart 0.1.4 (#713)

**What changed:** no container, component or relation. The BOM components `capi`, `capi-tenant` and `platform`
name chart `proxcloud-platform` 0.1.4 by the digest the registry serves
(`sha256:5351624ffd0a90ce2ba803760a5e018bb7c6e7bad4591ec3635552036ec97e7a`), and list 0.1.2 and 0.1.3 in
`upgradeFrom`. The row of the chart in [c2-containers.md](c2-containers.md) says which BOMs pin which version.

**Why:** the delete of a MachineDeployment the cluster's values no longer render (#686) needs `delete` on
`machinedeployments.cluster.x-k8s.io` for the provider's service account. On a managed-services platform that
ClusterRole comes from this chart, and the `platform` Application reverts a hand-applied one, so the rule reaches
such a platform only through the BOM: at install, or with the upgrade to this BOM, whose plan has the chart's three
rows and replaces no machine.

**Files:** `deploy/platform/platform-bom.yaml`, `internal/platformlife/testdata/render-seed-argocd.golden.yaml`,
`internal/platformlife/testdata/upgrade/*/plan.golden.json`, `internal/platformlife/{bom,plan,sandbox_run,sandbox_functions}_test.go`,
`deploy/charts/README.md`, `docs/managed-k8s.md`.
