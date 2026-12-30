### Changed

- **The build keeps the BOM of `0.19.1`.** Platforms installed by `v0.19.1` or upgraded to it can still apply
  their settings without `bom_unsupported`. `deploy/platform/previous/0.19.1.yaml` matches the release byte for byte
  (sha256 `2f83cab5318dc08491dc53dbe1ad85c521cfc9c2bfc32b2b3e857337d0589996`). The branch BOM and `PortalVersion`
  move to `0.19.2-dev` with the same pins.
