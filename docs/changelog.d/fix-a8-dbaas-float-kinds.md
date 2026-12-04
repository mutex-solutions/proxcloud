### Changed

- **Managed databases: `random_page_cost` and `autovacuum_vacuum_scale_factor` are offered as `float`** (#681, refs
  #661, `internal/cloud/dbaas/parameters.go`). The parameter catalog of a database service
  (`databaseParameters` in `GET /api/v1/project/{id}/service`) gave both the kind `int`, while their help text asks for
  `1.1` and for a fraction of a table, so a client that types its input by the kind could not send the values the
  settings are for. Their kind is now `float`: a client that reads `kind` sees a new value for these two entries. What
  `SET_PARAMETERS` accepts is unchanged: it took a fraction for both before, within the same range. The consoles do not
  read the kind. Checked by `TestValidateParameters`. Not verified on a lab.
- **Managed databases: three texts say what the API does** (#681, refs #661, `internal/platform/mcp/tools_client.go`,
  `web/admin/src/docs/content/reference/mcp-server.md`, `docs/managed-dbaas.md`). No behaviour changes.
  - A database's name is a free label. A create checks only that it is not empty, it need not be unique in the
    project, and the resource id is the identity. The `create_database` tool, the MCP server page and the guide say
    so.
  - `list_backups` and `create_backup` answer `400` for a database whose service has no backup object store. The
    service reports it as `databaseBackupConfigured`; the two tools, the MCP server page and the guide name the field.
  - `config.database.limits` (`maxCpu`, `maxMemoryGiB`, `maxStorageGiB`) is described in the guide. The installer
    registers the database provider without it and the admin form has no field for it, so until an operator sets it
    through the API a tenant can ask for any number of CPUs and any volume size.
