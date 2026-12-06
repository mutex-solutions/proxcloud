### Changed

- **The build carries the BOM of `0.14.1`** (#726, `deploy/platform/previous/0.14.1.yaml`, sha256
  `13a219725c78ab644e3d24f6c5195dc1121db3d48a514a50157bfa76a3984ac5`, the file of the tag byte for byte): a platform
  that `0.14.1` installed, or one moved to its BOM, is not refused (`bom_unsupported`) by a later build while the file
  is carried. Its pins are those of `0.14.1-rc.1`, so from it the plan to a BOM with those pins has one change, the
  release, record only, whether or not a run built sandboxes: no `workload/sandbox` row, no seed part, no machine
  replaced. It pins tenant cluster chart 0.1.20 and sandbox chart 0.2.2, so a platform on it is taken `spec.sandbox`
  in both placements (`TestSandboxIsOffered`) and `spec.sandbox.functions` with placement `shared`
  (`TestFunctionsNeedTheChartThisBuildPins`). No move to that BOM and no apply on such a platform was run on a lab by
  this change.
