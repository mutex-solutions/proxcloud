### Fixed

- The customer console includes region and provider charges in price previews and server details. Bills do not change
  (`internal/platform/project/clientpricing.go`).

### Added

- The MCP tools `list_flavors` and `create_server` accept an optional `serviceId` from `list_project_services`.
  Omit it to use the project's default compute provider (`internal/platform/mcp/tools_client.go`).
