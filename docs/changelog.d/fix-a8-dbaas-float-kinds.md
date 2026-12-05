### Changed

- **Managed databases: the settings that take a fraction are offered as `float`** (#681, refs #661,
  `internal/cloud/dbaas/parameters.go`). The parameter catalog of a database service (`databaseParameters` in
  `GET /api/v1/project/{id}/service`) gave five settings the kind `int`, though each takes a fraction:
  `random_page_cost` and `autovacuum_vacuum_scale_factor` (postgresql), `long_query_time` (mysql and mariadb) and
  `max_statement_time` (mariadb). A client that types its input by the kind could not send `1.1` or half a second.
  Their kind is now `float`: a client that reads `kind` sees a new value for these entries. What `SET_PARAMETERS`
  accepts is unchanged: it took a fraction for all five before, within the same range, and every value is still sent
  as a string (`"1.1"`; the JSON number answers `400`, as before), which the guide now says. The consoles do not read
  the kind. Checked by `TestValidateParameters`, `TestFractionalSecondsAreOfferedAsFloat` and
  `TestDbaasSetParametersValuesAreStrings`. Not verified on a lab.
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
