### Changed

- **Managed databases: a project has one database of a name** (#670, refs #661,
  `internal/platform/project/cloud_dbaas.go`). A create took any number of databases under one name, so a project could
  hold two `orders` and tell them apart by id only. A name that another database of the project has is now refused with
  `409 a database named <name> already exists in this project`. Two names that differ only in case or in the spaces
  around them are one name. A deleted database's name is free again, and databases made before keep their names. The
  name itself stays free text, as before: it is what people read, the id names the objects, and no character rule is put
  on it. Two creates of one name sent at the same moment can still both pass: the check takes no lock. The
  `create_database` MCP tool and the MCP server page say that the name must be free in the project
  (`internal/platform/mcp/tools_client.go`, `web/admin/src/docs/content/reference/mcp-server.md`). Not verified on a
  lab.
- **Project cloud routes: `?serviceId=` without a value is refused** (#670, refs #661,
  `internal/platform/project/cloud_writes.go`). An empty `serviceId` was read as no service named, so the call went to
  the project's Proxmox service: a database create sent that way answered `resource type "DATABASE_CLUSTER" is not
  supported on a Proxmox provider`. It now answers `400 serviceId must not be empty` before any provider is looked up,
  on the create, the delete, the action and the bulk action of `/project/{id}/cloud`, and on `quota-usage`,
  `gpu-capacity` and `public-networks`: a request that sent the parameter empty and was served by the default service is
  now refused. A request that sends no `serviceId` at all defaults as before, and the consoles name the service in the
  `x-service-id` header. Not verified on a lab.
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
