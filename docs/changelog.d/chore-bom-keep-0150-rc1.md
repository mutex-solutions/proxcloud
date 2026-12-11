### Changed

- **The build carries the BOM of the candidate `0.15.0-rc.1`** (`deploy/platform/previous/0.15.0-rc.1.yaml`, sha256
  `c2a46c54f7717afd356a3137204f21dcc7090c0a60737946fc2fbc4ac5b370e8`, the file of the tag byte for byte, with its
  eight goldens). A platform moved to that BOM (the candidate's lab rounds) is not refused (`bom_unsupported`) under a
  later build while the file is carried. The plan from it is the release, record only, plus, where a run built
  sandboxes, `workload/sandbox` 0.2.4 -> 0.2.5, class `chart` (sandbox-proxy replaced one replica at a time with its
  drain, node-setup rolled one node at a time without a containerd restart); no seed part and no machine replaced
  (`TestPreviousBOMsMoveCertManager`). It pins tenant cluster chart 0.1.21 and sandbox chart 0.2.4, so a
  platform on it is taken `spec.sandbox` in both placements (`TestSandboxIsOffered`) and `spec.sandbox.functions` with
  placement `shared` (`TestFunctionsNeedTheChartThisBuildPins`, the tenth kept BOM that is). The candidate's commit
  left the BOM of `release/v0.15` at `0.15.0-rc.1`; the release pull request of the second candidate `0.15.0-rc.2`
  adds the file together with its release line, so the branch never carried `0.15.0-dev` again in between.
