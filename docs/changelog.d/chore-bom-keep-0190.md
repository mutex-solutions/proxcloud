### Changed

- **The build keeps the BOM of `0.19.0`.** Platforms installed by `v0.19.0` or upgraded to it can still apply
  their settings without `bom_unsupported`. `deploy/platform/previous/0.19.0.yaml` matches the release byte for byte
  (sha256 `05a1f6367d18604a1b0d161b5607d926c5f85f2b909ecd47d9253b9057209878`). The branch BOM and `PortalVersion`
  move to `0.19.1-dev` with the same pins.
