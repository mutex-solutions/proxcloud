### Upgrade notes

- **MCP: `delete_volume` and `delete_sandbox` refuse an id of another type from the upgrade on** (#668, refs #664,
  `internal/platform/mcp/tools_client.go`). `delete_volume` shipped as "Delete a cloud resource (e.g. a volume)" and
  deleted whatever resource the id named. After the upgrade the two tools answer `409` and delete nothing for an id
  that is not a volume, or not a sandbox. A resource of a type with no delete tool of its own, such as a network, a
  security group or a floating IP, can no longer be deleted through MCP: delete it in the console or through the REST
  route (`DELETE /api/v1/project/{id}/cloud/{resourceId}`), which is unchanged.

### Added

- **MCP tools to delete a server, a Kubernetes cluster, a database and a DNS zone, and to detach a volume** (#668, refs
  #664, `internal/platform/mcp/tools_client.go`, `internal/platform/project/cloud_writes.go`). The client toolset could
  create these and remove them only through `delete_volume`, which sent whatever id it was given, and a volume on a
  server could not be deleted through MCP at all: `delete_volume` answers `409` until the volume is detached, and no
  tool detached one. `delete_server`, `delete_kubernetes_cluster`, `delete_database` and `delete_dns_zone` call `DELETE
  /api/v1/project/{id}/cloud/{resourceId}` with the new optional `?type=`: the route answers `409` and deletes nothing
  when the row is of another type, so a wrong id given to `delete_server` cannot delete a database, and `400` for a
  `type` that is empty or not a type name in capitals ([api.md](docs/api.md#route-groups)). Without `type` the route is
  unchanged. `delete_server` keeps the server's data volumes, detached and still billed, unless `deleteVolumes` is
  true, like the console's delete dialog. `delete_dns_zone` deletes the zone with every record left in it.
  `detach_volume` is the volume action `DETACH` the console uses and is annotated destructive; no tool attaches a
  volume again, that stays in the console. `TestTypedDeleteTools` and `TestDeleteType` check what the tools send and
  what the route takes as a type, `TestCloudDeleteRefusesAnotherType` (integration) the refusal, and that an id of
  another project answers `404` whatever type is named. Not verified on a lab.

### Changed

- **The MCP tools `delete_volume` and `delete_sandbox` delete only a volume and only a sandbox** (#668, refs #664,
  `internal/platform/mcp/tools_client.go`). They sent no type, so the id decided what was deleted, and `delete_volume`
  read "Delete a cloud resource (e.g. a volume)", which made it the tool for everything without a delete of its own.
  Both now send `?type=` like the four new delete tools: an id of another type answers `409` and nothing is deleted. A
  resource of a type with no delete tool of its own, such as a network, a security group or a floating IP, can no
  longer be deleted through MCP; the console and the REST route delete it as before (see the upgrade note).
  `TestTypedDeleteTools` checks the type each of the six tools sends. Not verified on a lab.
