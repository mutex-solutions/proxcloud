### Changed

- **The build carries the BOM of the candidate `0.14.1-rc.1`** (#723, `deploy/platform/previous/0.14.1-rc.1.yaml`,
  sha256 `32d9dcbe07439dc1462d91ea4f428a023efcf40a397e47e8bda96466647a0b4a`, the file of the tag byte for byte). A
  platform moved to that BOM (the candidate's drill) is not refused (`bom_unsupported`) under a later build while the
  file is carried. Its pins are those of `0.14.0` but the platform chart 0.1.4, which are the pins of this build, so
  the plan from it has one change, the release, record only, whether or not a run built sandboxes: no
  `workload/sandbox` row, no seed part, no machine replaced. `TestPreviousBOMsMoveCertManager` states that answer, and
  `TestUpgradeRollsNoMachine` compares twenty-four of the thirty-three previous BOMs with the BOM of this build, none
  of them rolling. It pins tenant cluster chart 0.1.20 and sandbox chart 0.2.2, so `TestSandboxIsOffered` holds that a
  platform on it is taken `spec.sandbox` in both placements, and `TestFunctionsNeedTheChartThisBuildPins` that it is
  one of the six kept BOMs under which `spec.sandbox.functions` is taken (placement `shared`). The candidate's commit
  left the BOM of `release/v0.14` at `0.14.1-rc.1`, and the release gate refuses only `-dev`: it is `0.14.1-dev`
  again, with the same pins. No move to that BOM and no apply on such a platform was run on a lab by this change.
