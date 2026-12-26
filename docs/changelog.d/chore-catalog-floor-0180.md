### Upgrade notes

- **A VM catalog that is pinned below serial `20261225060900` is refused** (`catalog_below_floor`). This concerns only a
  site whose catalog mode is `pinned`: pin a newer verified digest, or switch the mode to `follow` or `off`.

### Changed

- **The compiled serial floor of the VM catalog rises from `20261216020216` to `20261225060900`**
  (`internal/templateupdates/catalog_floor.go`), the serial of the published, attestation-verified catalog v1 when the
  first candidate of 0.18.0 was prepared. A new or reset site cannot be given an older signed catalog.
