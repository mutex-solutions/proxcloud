### Changed

- **The build keeps the BOM of `0.15.0`** (#924, `deploy/platform/previous/0.15.0.yaml`, sha256
  `328cffdcdd2eeb76b277dacff80f01dad309f52b8a00a4cc474e7f43a13d06a1`). Platforms installed or upgraded with `v0.15.0`
  can still apply their recorded BOM. The branch moves to `0.15.1-dev` with the same pins, so the
  plan from `0.15.0` changes only the release record, with or without sandboxes. The tenant cluster chart stays at
  0.1.21 and the sandbox chart at 0.2.5. Both sandbox placements remain available, and functions still require `shared`.
