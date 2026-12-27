### Changed

- **The build keeps the BOM of `0.18.1`**. Platforms installed by `v0.18.1` or upgraded to it can still apply
  their settings without `bom_unsupported`. `deploy/platform/previous/0.18.1.yaml` matches the release byte for byte
  (sha256 `d251bb118503bc916d7050b47ab52ad17f2a456dded43d54823b599ef3a5a04d`). The branch BOM and `PortalVersion`
  move to `0.18.2-dev` with the same pins.
