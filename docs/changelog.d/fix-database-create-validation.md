### Upgrade notes

- **Project cloud routes: a request that sends `?serviceId=` without a value is refused after the upgrade** (#670, refs
  #661, `internal/platform/project/cloud_writes.go`). It was read as a request that names no service in the parameter:
  the service of the `x-service-id` header served it where one was sent, else the project's default service. It now
  answers `400 serviceId must not be empty`, with or without the header, on the create, the delete, the action and the
  bulk action of `/project/{id}/cloud` and on `quota-usage`, `gpu-capacity` and `public-networks`. A client that sends
  the parameter empty must name the service in it or leave the parameter out: without the parameter the header, else
  the default, decides as before. The consoles are not concerned, they name the service in the `x-service-id` header
  and send no empty parameter. Not verified on a lab.

### Changed

- **Project cloud routes: `?serviceId=` without a value is refused** (#670, refs #661,
  `internal/platform/project/cloud_writes.go`). An empty `serviceId` was read as no service named, so the call went to
  the project's Proxmox service: a database create sent that way answered `resource type "DATABASE_CLUSTER" is not
  supported on a Proxmox provider`. It now answers `400 serviceId must not be empty` before any provider is looked up,
  on the create, the delete, the action and the bulk action of `/project/{id}/cloud`, and on `quota-usage`,
  `gpu-capacity` and `public-networks`: a request that sent the parameter empty and was served by the service of its
  `x-service-id` header, or by the default service, is now refused. A request that sends no `serviceId` at all is
  resolved as before, and the consoles name the service in the `x-service-id` header. Not verified on a lab.
- **Docs: `config.database.limits` is described** (#670, refs #661, `docs/managed-dbaas.md`). The per-instance maximums
  of a database provider were in no guide, the installer registers the provider without them, and absent they set no
  maximum: a create with 64 CPUs or 100000 GiB of storage is accepted. The guide now names the key, what it bounds and
  that the project quota does not count databases. No product code changes for it.

### Fixed

- **Managed databases: `LIST_BACKUPS` answers an empty list on a provider without a backup object store** (#670, refs
  #661, `internal/platform/project/cloud_dbaas.go`). It answered `400 this location has no backup object store
  configured`, so a caller that lists before it decides (the MCP tool `list_backups`) read a failure where there is
  nothing to list. `SET_BACKUP` and `CREATE_BACKUP` keep the `400`, and an engine without backups keeps its own. Not
  verified on a lab.
- **Managed databases: `random_page_cost` and `autovacuum_vacuum_scale_factor` are offered as fractions** (#670, refs
  #661, `internal/cloud/dbaas/parameters.go`). The parameter catalog of a database service typed both `int` while their
  help text asks for `1.1` and for a fraction of a table, so a client that types its input by kind could not send the
  values the settings are for. Their kind is now `float`. What `SET_PARAMETERS` accepts is unchanged: it already took a
  fraction for them. Not verified on a lab.
