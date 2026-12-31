### Added

- Project ISO storage now bills per rounded GiB from confirmed copy to confirmed removal. New default plans use the image rate. For existing plans, name the hourly `media` rule on `size_gb` exactly `Project ISO storage`. Catalog ISOs and unconfirmed copies remain free.

### Fixed

- A failed rescue attachment precheck no longer reserves a disc. Cleanup releases an unfinished server's ISO claims after confirming destruction of that build, without releasing another server's claims.
