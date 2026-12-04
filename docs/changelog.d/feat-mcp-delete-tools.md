### Added

- **MCP tools to delete a server, a Kubernetes cluster, a database and a DNS zone, and to detach a volume** (#668, refs
  #664, `internal/platform/mcp/tools_client.go`, `internal/platform/project/cloud_writes.go`). The client toolset could
  create these and remove them only through `delete_volume`, which sends whatever id it is given, and a volume on a
  server could not be deleted through MCP at all: `delete_volume` answers `409` until the volume is detached, and no
  tool detached one. `delete_server`, `delete_kubernetes_cluster`, `delete_database` and `delete_dns_zone` call `DELETE
  /api/v1/project/{id}/cloud/{resourceId}` with the new optional `?type=`: the route answers `409` and deletes nothing
  when the row is of another type, so a wrong id given to `delete_server` cannot delete a database, and `400` for a
  `type` that is empty or not a type name in capitals ([api.md](docs/api.md#route-groups)). Without `type` the route is
  unchanged, and so is what `delete_volume` and `delete_sandbox` do: they delete whatever resource the id names.
  `delete_server` keeps the server's data volumes, detached and still billed, unless `deleteVolumes` is true, like the
  console's delete dialog. `delete_dns_zone` deletes the zone with every record left in it. `detach_volume` is the
  volume action `DETACH` the console uses and is annotated destructive; no tool attaches a volume again, that stays in
  the console. `TestTypedDeleteTools` and `TestDeleteType` check what the tools send and what the route takes as a type,
  `TestCloudDeleteRefusesAnotherType` (integration) the refusal. Not verified on a lab.

### Changed

- **The MCP tool `delete_volume` describes itself as a volume delete** (#668, refs #664). It read "Delete a cloud
  resource (e.g. a volume)", which made it the tool for everything without a delete of its own. What it does is
  unchanged: it sends no type, so the id decides what is deleted.
