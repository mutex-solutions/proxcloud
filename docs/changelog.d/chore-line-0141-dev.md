### Changed

- **The platform BOM on `release/v0.14` is `0.14.1-dev`, and the build carries the BOM of `0.14.0`**
  (#702, `deploy/platform/platform-bom.yaml`, `deploy/platform/previous/0.14.0.yaml`, sha256
  `1c63049c158fb370ff9a2312b6c3d75e3d585ae45c79406a5f7237b49fae1e75`, the file of the tag byte for byte). The
  branch was cut at the tag `v0.14.0`, whose BOM is `0.14.0`: a build of the branch with a fix in it would call
  itself `0.14.0`, and the release gate refuses only `-dev`. The kept BOM, its goldens and the lines of the test
  tables are those `main` holds (#698, the same commit, picked), so both branches carry the same bytes for
  `0.14.0`. For an upgrade: a platform installed by `v0.14.0` or moved to its BOM is not refused
  (`bom_unsupported`) under a build of the branch, and the pins of the branch are those of `0.14.0`, so the plan
  from it has one change, the release, record only: no machine replaced. `0.14.1-dev` is a development build like
  every `-dev` BOM: it is never an upgrade target and is not kept under `previous/`. No move to that BOM and no
  apply on such a platform was run on a lab by this change.
