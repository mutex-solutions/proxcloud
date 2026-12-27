### Changed

- **The build keeps the BOM of `0.18.0`** (#1450). Platforms installed by `v0.18.0` or upgraded to it can still
  apply their settings without `bom_unsupported`. `deploy/platform/previous/0.18.0.yaml` matches the tag byte for byte
  (sha256 `6a04c6bcba7e0c1b9ea33cffded66d164134374f10b51a54892112a9c1314ec4`). The branch BOM moves to `0.18.1-dev`
  with the same pins, and `PortalVersion` with it.
