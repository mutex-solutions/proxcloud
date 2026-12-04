### Changed

- **The platform BOM on `main` is `0.15.0-dev`, and the build carries the BOM of `0.14.0`**
  (#698, `deploy/platform/platform-bom.yaml`, `deploy/platform/previous/0.14.0.yaml`, sha256
  `1c63049c158fb370ff9a2312b6c3d75e3d585ae45c79406a5f7237b49fae1e75`, the file of the tag byte for byte). The
  `v0.14.0` release commit left the BOM at `0.14.0`, and the release gate refuses only `-dev`. For an upgrade: a
  platform installed by `v0.14.0` or moved to its BOM is not refused (`bom_unsupported`) under a later build while
  the file is carried, and its pins are those of `main`, which are those of `0.14.0-rc.1` and `0.13.0`, sandbox chart
  0.2.2 among them, so the plan from it has one change, the release, record only, whether or not a run built
  sandboxes: no `workload/sandbox` row, no seed part, no machine replaced. `TestPreviousBOMsMoveCertManager` states
  that answer, and `TestUpgradeRollsNoMachine` compares twenty-three of the thirty-two previous BOMs with the BOM on
  `main`, none of them rolling. It pins tenant cluster chart 0.1.20 and sandbox chart 0.2.2, so `TestSandboxIsOffered`
  holds that a platform on it is taken `spec.sandbox` in both placements, and `TestFunctionsNeedTheChartThisBuildPins`
  that it, `0.14.0-rc.1`, `0.13.0`, `0.13.0-rc.2` and `0.13.0-rc.1` are the five kept BOMs under which
  `spec.sandbox.functions` is taken (placement `shared`). No move to that BOM and no apply on such a platform was run
  on a lab by this change.
