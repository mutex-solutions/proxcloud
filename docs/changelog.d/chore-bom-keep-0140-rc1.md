### Changed

- **The platform BOM on `main` is `0.14.0-dev` again, and the build carries the BOM of `0.14.0-rc.1`** (#PRNUM,
  `deploy/platform/platform-bom.yaml`, `deploy/platform/previous/0.14.0-rc.1.yaml`, sha256
  `9c4f1deed8d39da732cb6e1a519de633bd4fd3102d8c67bcd1622b86459e16bc`, the file of the tag byte for byte). The
  candidate's commit left the BOM at `0.14.0-rc.1`, and the release gate refuses only `-dev`. A platform moved to that
  BOM is not refused (`bom_unsupported`) under a later build while the file is carried. Its pins are those of `main`,
  which are those of `0.13.0`, sandbox chart 0.2.2 among them, so the plan from it has one change, the release, record
  only, whether or not a run built sandboxes: no `workload/sandbox` row, no seed part, no machine replaced.
  `TestPreviousBOMsMoveCertManager` states that answer, and `TestUpgradeRollsNoMachine` compares twenty-two of the
  thirty-one previous BOMs with the BOM on `main`, none of them rolling. It pins tenant cluster chart 0.1.20 and sandbox
  chart 0.2.2, so `TestSandboxIsOffered` holds that a platform on it is taken `spec.sandbox` in both placements, and
  `TestFunctionsNeedTheChartThisBuildPins` that it, `0.13.0`, `0.13.0-rc.2` and `0.13.0-rc.1` are the four kept BOMs
  under which `spec.sandbox.functions` is taken (placement `shared`). No move to that BOM and no apply on such a
  platform was run on a lab by this change.
