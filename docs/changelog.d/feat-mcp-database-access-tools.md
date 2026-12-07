### Added

- **MCP tools to connect to a database, set its users and settings, read a server's protection and attach a volume**
  (#759, refs #661, #663, `internal/platform/mcp/tools_client.go`). A database made through MCP could not be used
  through MCP: no tool returned its credentials. `get_database_connection` is the action `GET_CONNECTION_INFO` (host,
  port, database, user, password and URI of the built-in user); like `get_kubeconfig`, it puts a credential into the
  agent's conversation, and its description says so. `set_database_access` is `MANAGE_ACCESS` (the logical databases
  and users, the password of each new user returned once) and is annotated destructive: the lists are the whole set,
  and a database left out is dropped with its data. `set_database_parameters` is `SET_PARAMETERS` (the whole set of
  runtime settings; the catalog is `databaseParameters` in `list_project_services`). `get_server_protection` is
  `GET_PROTECTION`, the state and availability of the Protected add-on, which `get_cloud_resource` shows only while it
  is on. `attach_volume` is `ATTACH`: a volume detached with `detach_volume` goes back to its server, or to another,
  through MCP too. The routes and their answers are unchanged. `TestClientComputeTools` and `TestClientManagedTools`
  check the action each tool sends, `TestMCPToolCallsPassTheWriteLimit` the two new read tools. Not verified on a lab.
