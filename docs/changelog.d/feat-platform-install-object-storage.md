### Added

- **Managed services: object storage run path** (`internal/platformlife/objectstore_run.go`). With
  `spec.objectStore` enabled and a BOM that declares the store components, an apply renders the two RustFS
  stores and the services gateway as BOM components; creates the pair's data claims through the claim
  journal after checking the `std` StorageClass against the boot storage; generates the root credentials
  (sealed in `platformSecret`, written only as Kubernetes Secrets) and the limited `cnpg-backup` user of the
  internal `cnpg-backups` bucket; applies the egress-fence Cilium policies; runs the internal-store bootstrap
  Job; registers a `rustfs` provider and applies `spec.tenants.attach` to it; and adds Check rows for both
  stores Ready, the admin API / bootstrap Job, system-node free space, and a no-copy-outside-the-host warning.
  The shipped BOM declares no store components, so the store block stays refused until the BOM pins them; no
  store is provisioned by this change alone.
