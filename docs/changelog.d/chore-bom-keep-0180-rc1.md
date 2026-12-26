### Changed

- **The build keeps the BOM of `0.18.0-rc.1`** (#1419). Platforms installed by `v0.18.0-rc.1` or upgraded to it can
  still apply their settings without `bom_unsupported`. `deploy/platform/previous/0.18.0-rc.1.yaml` matches the tag
  byte for byte (sha256 `f6e3c0de29bb905ba5176bf2fdfcca58016e49ba52f160c63425583c28321871`). With the same pins,
  only the release record changes. The branch BOM returns to `0.18.0-dev`; `PortalVersion` stays there.
