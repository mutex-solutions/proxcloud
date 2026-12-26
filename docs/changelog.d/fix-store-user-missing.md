### Fixed

- **A bucket can be created again after the managed object store was removed and installed again**
  (`internal/cloud/client/objectstore_rustfs.go`, `internal/platform/project/cloud_writes.go`). The new store did
  not know the project's S3 user, so the create answered `500`. It now answers `409` and asks to rotate the
  project's S3 credentials, which makes the user again; the bucket it made is removed.
