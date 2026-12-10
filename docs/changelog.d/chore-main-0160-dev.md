### Changed

- **The platform BOM on `main` is `0.16.0-dev`** (`deploy/platform/platform-bom.yaml`): `release/v0.15` was cut from
  `main` at `7fe8bebd`, and `main` holds the next minor. The release line alone changes, with the two goldens that
  carry it; no pin changes and no BOM is added to the kept ones.
