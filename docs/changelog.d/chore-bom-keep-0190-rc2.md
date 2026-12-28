### Changed

- **The build keeps the BOM of `0.19.0-rc.2`.** Platforms installed by the candidate or upgraded to it can still apply
  settings without `bom_unsupported`. `deploy/platform/previous/0.19.0-rc.2.yaml` matches the tag byte for byte
  (sha256 `5c090d02f43e0cd28124bd6618cda4b62ee1589927cf765e2135f34a53af417f`). The branch BOM returns to `0.19.0-dev`.
  No pins change. An upgrade from the candidate to a release with the same pins changes only the release record.
