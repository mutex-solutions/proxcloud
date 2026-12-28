### Changed

- **The build keeps the BOM of `0.19.0-rc.1`.** Platforms installed by the candidate or upgraded to it can still apply
  settings without `bom_unsupported`. `deploy/platform/previous/0.19.0-rc.1.yaml` matches the tag byte for byte
  (sha256 `94a108992d2589472344edc8039b55dea897a6c9a502ee84feb0d85e799f2ec0`). The branch BOM returns to `0.19.0-dev`.
  No pins change. An upgrade from the candidate to a release with the same pins changes only the release record.
