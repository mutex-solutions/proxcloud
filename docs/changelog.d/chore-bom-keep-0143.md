### Changed

- **The build carries the BOM of `0.14.3`** (#847, `deploy/platform/previous/0.14.3.yaml`, sha256
  `70979d664fb9ce8120365220c2048fcc2e77b354fb547d76d2a35efc65119f6e`, the file of the tag byte for byte): a platform
  that `0.14.3` installed, or one moved to its BOM, is not refused (`bom_unsupported`) by a later build while the file
  is carried. Its pins are those of the branch, so from it the plan to a BOM with those pins has one change, the
  release, record only, whether or not a run built sandboxes: no `workload/sandbox` row, no seed part, no machine
  replaced. It pins tenant cluster chart 0.1.20 and sandbox chart 0.2.3, so a platform on it is taken `spec.sandbox`
  in both placements (`TestSandboxIsOffered`) and `spec.sandbox.functions` with placement `shared`
  (`TestFunctionsNeedTheChartThisBuildPins`). No move to that BOM and no apply on such a platform was run on a lab by
  this change.
