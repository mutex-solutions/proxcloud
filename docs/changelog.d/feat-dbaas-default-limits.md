### Upgrade notes

- **A managed database has default maximums: 32 vCPU, 128 GiB memory and 2048 GiB storage** (#PRNUM, refs #661,
  `internal/platform/externalservice/dbaas.go`, `docs/managed-dbaas.md`). A key of `config.database.limits` that is
  absent or 0 now takes its default instead of setting no maximum, and the installer registers the provider without
  the block. A database already above a limit keeps running, but it cannot be resized upward, by `RESIZE`,
  `RESIZE_STORAGE` or the autoscale tick, until the operator raises the limit: set `maxCpu`, `maxMemoryGiB` or
  `maxStorageGiB` on the database provider.

### Changed

- **A database's CPU, memory and storage are bounded when the provider sets no limits** (#PRNUM, refs #661,
  `internal/platform/externalservice/dbaas.go`, `internal/cloud/dbaas/autoscale.go`, `docs/managed-dbaas.md`,
  `docs/managed-services.md`). A provider without `config.database.limits` let a tenant ask for any number of CPUs and
  any volume size, and the project quota does not count databases. A limit left out or 0 now takes 32 vCPU, 128 GiB
  or 2048 GiB, as a sandbox limit takes its default. The limits bound the create, `RESIZE`, `RESIZE_STORAGE`, the
  `SET_AUTOSCALE` ceilings and the `databaseLimits` the database service shows; above them the answer is `400`. The
  autoscale tick now also stops at the provider's limit when a database's own ceiling was stored above it.
  `TestDbaasConfigDefaultLimits` and `TestAutoscaleTick` check it. Not verified on a lab.
