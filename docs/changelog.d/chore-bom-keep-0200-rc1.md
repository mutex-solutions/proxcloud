### Changed

- **The build keeps the BOM of `0.20.0-rc.1`.** Platforms installed by the candidate or upgraded to it can still apply
  settings without `bom_unsupported`. `deploy/platform/previous/0.20.0-rc.1.yaml` matches the tag byte for byte
  (sha256 `3d245daff4bc1e622b64c879c0b80f0ae6f780160893bf18de2fb0b12a7997c2`). The branch BOM returns to `0.20.0-dev`.
  No pins change. An upgrade from the candidate to a release with the same pins changes only the release record.
