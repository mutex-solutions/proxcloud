### Upgrade notes

- **An operation on a server that is still being built answers `409` with `Retry-After`, where it answered `404`**
  (#691, refs #689, `internal/platform/project/cloud_zones.go`, `handler.go`, `cloud_writes_pve.go`,
  `cloud_network_pve.go`, `cloud_protect_pve.go`, `cloud_egress_pve.go`, `internal/platform/mcp/tools_client.go`). This
  is for a server of the caller's own project whose create has not finished. The message is `The server is still being
  created. Try again in a moment` and the header is `Retry-After: 10`. A client that waited for a new server by trying
  again on `404` `Server not found` now has to try again on this `409`: wait the seconds the header gives, send the same
  request, and do so again while the answer stays this one. A server in another project, and an unknown resource id,
  answer `404` as before. No stored data changes, and nothing is to be done at the upgrade.

### Fixed

- **Servers: a server that is still being built answers `409` "still being created" with `Retry-After`, not `404`**
  (#691, refs #689, `internal/platform/project/cloud_zones.go`, `handler.go`, `cloud_writes_pve.go`,
  `cloud_network_pve.go`, `cloud_protect_pve.go`, `cloud_egress_pve.go`, `internal/platform/mcp/tools_client.go`). A
  server is built under a build name and gets the tenant's name at the end of its create, before the create answers. The
  lookup every server operation shares (`ResolveVM`) refuses a VM whose node still reports a build name, or, when the
  node cannot be asked (it is down, its status read fails, or its answer has no name), one the cluster list still shows
  under its build name. That refusal was answered `404` `Server not found`, the answer of a server that is gone, so a
  caller had no reason to try again. It is now `409` `The server is still being created. Try again in a moment` with
  `Retry-After: 10`. A server whose create has answered is not refused while only the list lags (#694): its operations
  answer `200` or `202`, as in v0.14.1. The 10 seconds say when to ask again, not that the server is built by then: a
  build can take minutes. The one function that maps Proxmox errors to answers (`upstreamErr`) gives the answer, so a
  snapshot, a backup, a power action, a delete, a volume attach and a security group attach have it. The handlers that
  looked the server up themselves and discarded the lookup's error have it too: rebuild, a volume created on a server, a
  volume retype, an image from a server, the public network actions, the read after a protection action, the egress
  policy, and `GET_CONSOLE_STATE`, which keeps its own `409` `The server cannot be read right now` for a server that
  cannot be read. Nothing is changed or deleted by a refused request. The pool is still checked first: a VM in another
  project's pool answers `404` `Server not found`, also while it is being built. The error model in
  [api.md](docs/api.md#error-model), [cloud-integration.md](docs/cloud-integration.md) and the description of the
  `create_server` tool say what the `409` means. Checked through the router with a fake Proxmox API against PostgreSQL
  (`TestServerStillBeingBuiltAnswersRetry`: eleven operations on a server that is being built, a server that cannot be
  read, a VM in another project's pool and an unknown resource id) and in `TestPVEVolumeErr`, `TestServerLookupErr` and
  `TestStillBeingCreatedAnswersRetryAfter`; the eleven operations fail on the previous `main`. The public network
  actions have no test through the router, because the test site has no public address store: there the answer is held
  by the unit test of the helper they call (`TestServerLookupErr`) alone. Not verified on a lab.
