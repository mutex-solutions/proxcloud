### Changed

- **The compiled serial floor of the VM catalog rises from `20261225060900` to `20261229084837`**
  (`internal/templateupdates/catalog_floor.go`), the serial of the published, attestation-verified catalog v1 when the
  first candidate of 0.20.0 was prepared. A new or reset site cannot be given an older signed catalog.

### Upgrade notes

- **A VM catalog that is pinned below serial `20261229084837` is refused** (`catalog_below_floor`). Pin a newer
  verified digest, or switch the mode to `follow` or `off`. The portal uses its built-in list until then. A site that
  uploads its catalogs by hand has to upload a newer one.
