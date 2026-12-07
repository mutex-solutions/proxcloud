### Changed

- **The build carries the BOM of `0.14.2`** (#782, `deploy/platform/previous/0.14.2.yaml`, sha256
  `87c6a5e00e868c153697d1265f207117873b9f0d1ab03e0f8d01f4d06e552877`, the file of the tag byte for byte): a platform
  that `0.14.2` installed, or one moved to its BOM, is not refused (`bom_unsupported`) by a later build while the file
  is carried. Its pins are those of `0.14.1`, so from it the plan to a BOM with those pins has one change, the
  release, record only, whether or not a run built sandboxes: no `workload/sandbox` row, no seed part, no machine
  replaced. It pins tenant cluster chart 0.1.20 and sandbox chart 0.2.2, so a platform on it is taken `spec.sandbox`
  in both placements (`TestSandboxIsOffered`) and `spec.sandbox.functions` with placement `shared`
  (`TestFunctionsNeedTheChartThisBuildPins`). No move to that BOM and no apply on such a platform was run on a lab by
  this change.
