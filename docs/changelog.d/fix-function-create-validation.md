### Upgrade notes

- **Functions: a create, an update and a rollback refuse requests they used to take** (#672, refs #662,
  `internal/platform/project/cloud_function.go`, `internal/cloud/function/function.go`,
  `internal/platform/mcp/mcp.go`, `internal/platform/mcp/tools_client.go`). Before the upgrade, check what an API
  client or a script sends to the function routes. A body must hold only the keys its route documents, each written
  once and in its exact letter case: a client that sends back the function object it read gets `400`. `port`,
  `cpuMillis`, `memoryMi`, `idleSeconds`, `maxInstances` and `concurrency` must not be written as `0`. On a create,
  leave the field out or send `null` for the default. On an update a field left out or `null` keeps the stored value,
  so a client that sent `0` to get the default back must send the default value itself. An MCP client must pass
  `create_function`, `update_function` and `rollback_function` only the arguments they declare. The customer console
  sends none of these. What each request answers now is under "Fixed": "a field the API does not know is refused" and
  "a number written as `0` is refused".

### Fixed

- **Functions: a field the API does not know is refused, not taken and ignored** (#672, refs #662,
  `internal/platform/project/cloud_function.go`, `internal/platform/mcp/mcp.go`,
  `internal/platform/mcp/tools_client.go`). A create or an update refused `gpu`, `source`, `exposure: public`, `domains`
  and `publicRateLimit` by name, and took every other key it did not know: `hostname`, `repository`, `publicEndpoint` or
  `gpus` came back as a plain function from an image. A create, an update and a rollback now answer `400` "`<key>`:
  unknown field" for a top-level key that is not one of theirs, and "`<key>`: field written twice" for one that is
  repeated; a key that is no short identifier is refused without being repeated. Keys are now matched in their exact
  letter case: `"Image"` or `"Port"` used to be taken and now get `400`, as does a caller that sent the whole function
  object back. Before, an update with `"Env"` merged into the stored environment instead of replacing it. Two keys are
  still taken and dropped, `secretNames` and `secretsVersion`, and a key inside `registryAuth` that the route does not
  read is still ignored. Through MCP the field never reached the API: the tool dispatch drops an argument a tool does
  not declare, so `create_function` with `gpu: 1` deployed a plain function while its description said "is refused".
  `create_function`, `update_function` and `rollback_function` now refuse such an argument by name before any request is
  made; the other tools drop it as before. Not verified on a lab.
- **Functions: a number written as `0` is refused with its range, not read as the default** (#672, refs #662,
  `internal/cloud/function/function.go`, `internal/platform/project/cloud_function.go`). `port: 0` was stored as 8080,
  so an image listening on another port never became ready; `maxInstances: 0` became 1, `concurrency: 0` 50, and
  `cpuMillis`, `memoryMi` and `idleSeconds` their defaults, on a create and on an update. An explicit `0` in one of
  these six now answers `400` with the field's range, also from a caller that sent `0` to get a default back. Left out
  or `null` they are still the default (an update keeps what is stored), and `minInstances: 0` is still scale to zero.
  Not verified on a lab.
- **Functions: a suspended function shows no instance** (#672, refs #662,
  `internal/platform/project/cloud_function.go`). Right after a suspend the answer was `SUSPENDED` with `instances: 1`,
  the count the cluster keeps while it stops them. Not verified on a lab.
- **Functions: an empty body and a value of the wrong type are told what is wrong** (#672, refs #662,
  `internal/platform/project/cloud_function.go`). Both were answered "invalid request body". An empty body now answers
  "the request body is empty: send a JSON object", and a value of the wrong type names the route's own key that holds
  it, as the route spells it ("`env`: invalid value"), never the value or the name of a variable or secret. Every other
  body that does not decode keeps the fixed words, because it may hold a secret.
- **The write limit's `429` says how long to wait** (#672, refs #662, `internal/server/limits.go`,
  `internal/platform/mcp/tools_client.go`, `docs/managed-functions.md`). The seconds of `Retry-After` are now in the
  message too ("try again in 3 s"): an MCP tool call passes on the text of an answer and not its headers. Every MCP
  request is a `POST /mcp`, so a tool call, a read included, takes a token of the caller's write bucket;
  `create_function` and the documentation now name an interval for following a rollout (every 2 seconds or slower), and
  say that an update or a rollback answers with the config that serves until the rollout settles.
