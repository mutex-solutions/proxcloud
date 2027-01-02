# API Overview & Conventions

This is an orientation and conventions doc for contributors — not an exhaustive
endpoint reference. The admin console's docs (`/docs/reference/overview`, and the MCP
tool reference at `/docs/reference/mcp-server`) are hand-written markdown pages
(`web/admin/src/docs/content`); the route source (`internal/server/server.go` and each
package's `Routes`) is the authority. `/openapi.json` serves the embedded OpenAPI 3.1
document of the customer API (`internal/server/openapi.json`, `internal/server/openapi.go`):
every route registered under `/api/v1` except the operator `/api/v1/admin/**` routes and
the provider callbacks under `/api/v1/internal/**`. Read each operation's status, media type
and schema rather than assuming a `data` envelope. Cloud resource and action payloads can
vary by provider. `TestOpenAPIParity` checks the router in both directions, unique JSON keys
and operation IDs, path parameters, references and generated response placeholders. Run
`go test ./internal/server -run TestOpenAPIParity -update` to add or drop operations, then
describe the actual inputs and replace each generated `Success` response. Run
`go test ./internal/server -run TestOpenAPI` to check route and body coverage.
Omit the payload for writes marked `NoRequestBody`; do not send `{}`. A successful response
with no `content` has no HTTP body, which is different from an empty JSON object. The console's
`101` response switches to WebSocket frames rather than carrying an HTTP body.
The E2B API publishes its own document at `/e2b/openapi.json`.

ProxCloud exposes three HTTP surfaces, all mounted on the same router
(`internal/server/server.go`):

| Surface | Base path | Auth | Style | Envelope |
|---------|-----------|------|-------|----------|
| Customer API | `/api/v1` | OIDC JWT (`auth.main` or `auth.admin` realm) **or** a customer's `pk.sk` personal access token or `pct_` project token | camelCase | `CustomHttpResponse` (`{data,errors,paging,...}`) |
| Admin API | `/admin-api/v1` | SigV4 **or** admin-api-realm JWT | snake_case | `{data}` / `{data,next_marker}` / `{error}` |
| MCP | `/mcp` | OIDC JWT **or** a `pk.sk` key (personal access token or admin hmac key) or `pct_` project token | MCP tools | JSON tool results |
| E2B-compatible sandboxes | `/e2b` | a project's sandbox API key (`X-API-Key`) | E2B's camelCase | E2B's `{code, message}` errors; [e2b-compat.md](e2b-compat.md), document at `/e2b/openapi.json` |

All four are described in `docs/auth.md`. The management port (`:8081`, separate
from the API port `:8080`) additionally serves health probes and, only with
`PROXCLOUD_JOBS_DEBUG_TRIGGERS` on, the debug triggers. `POST /debug/run-project-deletion`
requires an operator console bearer with `admin:project:delete` and returns `409`
if a sweep is running. `POST /debug/run-network-peerings` runs one maintenance pass
and requires an operator console bearer with `admin:service:manage`. Other debug triggers are unauthenticated; see
`docs/configuration.md`. On demand in production, use `/api/v1/admin/job/*`
([jobs-scheduling.md](jobs-scheduling.md#manual-triggers)).

## Customer API — `/api/v1`

Authenticated with a customer (`auth.main`) JWT, a personal access token or a [project token](#project-tokens); operator-console JWTs reach `/api/v1/admin/**`. Responses use the `CustomHttpResponse`
envelope (`pkg/httpx/response.go`):

```json
{ "data": { ... }, "errors": null, "paging": null, "redirectUrl": null, "authRedirect": null }
```

- **Null fields are omitted** on the wire (only non-null fields serialize). An
  empty/`null` data response is `{}`.
- Field names are **camelCase**.
- A single error is an object (not an array): `{ "errors": { "code": <int>, "message": "<key>" } }`.
- A few endpoints return a bare object/list with no envelope (e.g.
  `account/details`, some affiliate reads) via `Raw`.
- A body that is not valid JSON, or has a value of the wrong type, is a `400` and
  changes nothing (`httpx.Decode`, `httpx.DecodeOptional`). The name of a project
  or an organization follows `httpx.Name`: 1 to 255 characters on one line,
  without control characters; the spaces around it are cut.

### Managed Vault setup

`GET /api/v1/project/{id}/vault?serviceId=…&location=…` returns `disabled`,
`pending`, `ready`, `unavailable`, `review` or `removing`. Pending means setup was recorded
but the namespace is not ready for secret or key operations. Unavailable means
that the project has a Vault there but the operator has switched the location
off: it can only be removed. Review means that the operator has restored the
location from a backup and that this project's access or data is not proven: data
routes answer `409` until a Vault administrator [ends the review](#managed-vault-review-after-a-restore)
or removes the Vault. The answer does not expose namespace details.
The overview does not create or configure a namespace.

These fields are absent when the value is not known or not for the caller, never zero instead:

| Field | Meaning |
|---|---|
| `price` | `secretHour` and `keyHour` per completed hour as decimals, and `currency`. Absent when no single rate applies, so nothing is charged. |
| `measuredAt`, `measuredStale` | The last measurement of the usage for billing, and whether it is more than an hour old. |
| `backupAt`, `backupStale` | The last verified backup of the location, and whether the next one is late or failed. |
| `voters` | The servers that hold the data. With `1` Vault is unavailable while that server is down. |
| `nextLoginExpiry` | Only with `vault:admin`: when the next active application login expires. |
| `connection` | Only with `vault:read` and `project:cloud_resource:api_access`, while the workload endpoint is verified: `address`, `namespace`, `region`, `kvMount` and `transitMount`. `consoleUrl` opens the browser console of OpenBao in this namespace, without a credential; it is there only while the location serves that console. |

If `canEnable` is `true`, an eligible interactive customer may send `{}` to
`POST /api/v1/project/{id}/vault/enable` with the same service and location.
The server rechecks access and site readiness and resumes the saved generation
if there is one. A refused or unconfirmed request is not proof of failure;
check the overview before another explicit attempt. The server never replaces
an unexpected namespace or inventory row.

### Managed Vault review after a restore

If `canReview` is `true`, a Vault administrator can end the review in an interactive session. Project tokens and
personal access tokens cannot. `GET /api/v1/project/{id}/vault/review` with the same service and location changes
nothing and returns names and versions, never a value:

- `lostSecrets` and `lostKeys`: the project recorded them, but the backup does not have them.
- `changedSecrets` and `changedKeys`: the newest version in the backup (`restored`) is not the recorded one (`recorded`).
- `unknownSecrets` and `unknownKeys`: they are in the backup, but the project did not record them. A name that was
  deleted and made again after the backup is both lost and unknown, because the backup has the earlier item.
- `members`: everybody with a Vault right in this project now. `endedLogins`: application logins to make again.
- `usable`: `false` when the backup has no complete namespace of this project. The Vault can then only be removed.
- `digest`: of everything above and of the recovery case.

If the portal cannot finish the inventory walk, either review request returns `503` without treating any path as lost.

`POST` to the same path with `{"confirm": "<project name>", "digest": "…"}` opens the Vault and answers with the state
`ready`. `409` means that something changed after the `GET`: read the review again. Lost names leave the project's
records, and earlier application logins stay ended. Unknown names go into quarantine: they count toward the limits,
are not charged, and no route or application login reads, uses or overwrites them. `GET …/vault/secrets` and
`GET …/vault/keys` list them in `quarantined`. An administrator takes one into the project again with
`POST …/vault/quarantine/release` and `{"path": "shop/db", "confirmation": "shop/db"}`, or `key` in place of `path`.

### Managed Vault removal

If `canRemove` is `true`, a Vault administrator with `project:cloud_resource:manage` may send
`{"confirm": "<project name>", "secretCount": 3, "keyCount": 1}` to
`POST /api/v1/project/{id}/vault/remove` with the same service and location. The numbers are those of the
overview; `409` means that they changed. The answer has the state `removing`: every login and session has ended,
and the overview shows this state until the namespace is gone. It cannot be cancelled. A repeat is the same answer.
The `vaultRemovals` [maintenance job](jobs-scheduling.md#maintenance-jobs) takes a last backup if the Vault held data
and then deletes the recorded namespace. After that the state is `disabled`, and `POST …/enable` starts with a new,
empty namespace.

Without `secretCount` and `keyCount` the same request takes a Vault that has no namespace off the project and answers
`detached`. With a namespace it answers `409`. Only an operator can attach the location again.

A project that moves to another organization takes its Vaults along: the data stays, every session ends, and every
application login is blocked and has to be issued again. The move answers `409` while a request works in the Vault.

### API level

For CLI and provider behavior across reads, creates and deletion, see the [IaC contract](iac.md).

Every answer to an authenticated caller carries the header `X-Proxcloud-Api-Level`: one whole number for what this
API can do. It goes up by one with each change a client can depend on and never goes down. A client that needs a
feature reads the header on its first call and stops, before it writes anything, when the number is lower than the
level that added the feature. A site that sends no such header is older than level 1. The header describes only the
replica that answered. During a rolling upgrade, wait until every replica answers at the level you need
before relying on it, even if the first response already says so.

| Level | Adds |
|---|---|
| 1 | The header itself |
| 2 | `Retry-After` on a network change that met the site's network lock, and on a security group create or a rule add, edit or delete that met a busy firewall before its first write, and on those and a group delete that could not start for the provider's other security group changes ([Error model](#error-model), `409`) |
| 3 | `GET /api/v1/project/{id}/public-networks` answers a `read`, `manage` or `full` project token |
| 4 | Live NIC network and security group IDs on server detail reads; load balancer flavor, bucket object lock and cluster allowed CIDRs on resource reads; `result.rules` on security group rule writes |
| 5 | `LIST_EXTENSIONS`, `ENABLE_EXTENSION` and `DISABLE_EXTENSION` on a managed PostgreSQL database |
| 6 | Optional `data.expected` on `SET_NODE_GROUPS` and `UPDATE_CONFIG` protects a whole-set edit from overwriting a change since the last read |
| 7 | [Create-key lookup](#creating-a-resource-once-idempotency-key) for the same caller and project. An unconfirmed registered cluster or database is `UNCERTAIN`, even when the response already includes a row ID. |
| 8 | `data.securityGroupIds` on a Proxmox server create picks groups by exact ID; `ifServerUUID` with `ifNoBackups` on a server delete refuses a VM that is not the one you read ([IaC contract](iac.md)) |
| 9 | [Scoped lifecycle reads](iac.md#deletion-and-adoption) distinguish registered cluster and database rows from final release; [project locations](#project-locations) advertise eligible load balancer offers. |
| 10 | `data.gatewayMode` on a Proxmox network create and `data.gateway` on a server create from an ISO ([Networks with your own gateway server](#networks-with-your-own-gateway-server)). The provider must also offer it. |
| 11 | [Project metrics](#project-metrics) and the `metrics` token level. Check `data.projectMetrics` on `GET /api/v1/init/{projectId}` for site availability. |
| 12 | [HTTP rules and cookie sessions](#http-rules-and-cookie-sessions-on-a-load-balancer) in a load balancer's `UPDATE_CONFIG` and row. `lbHttpRouting` on the [project location](#project-locations) says whether the site offers them. |
| 13 | [Project apps](#project-apps-proxmox) (`/apps` routes and `APP` orders), `data.createFailure` on failed server creates, [network peerings](#network-peerings), [access grants](#access-grants), custom domains and Buildpacks for functions, [coding tasks](#coding-tasks) and [reverse names](#reverse-names) of public addresses (`GET /api/v1/project/{id}/public-addresses` for `read`, `manage` or `full` project tokens, `PUT` and `DELETE .../{serviceId}/{ip}/reverse` for `manage` or `full`). |
| 13 | `GET` and `PUT /organizations/{id}/sso` support `guestAccess` for [Microsoft Entra B2B guests](auth.md#per-organization-sso-guard). |

The [customer ISO media routes](customer-iso.md#project-api) and [server installation actions](customer-iso.md#install-a-server) are provider-gated. API level 6 alone does not indicate that a provider can import or boot media. `SERVER` accepts `data.source.type: "media"` instead of `imageId` only with qualified media and a bootable storage profile. The stopped-server actions are `ATTACH_MEDIA`, `BOOT_FROM_MEDIA`, `EJECT_MEDIA` and `SET_GUEST_AGENT`.

The [operator site catalog API](customer-iso.md#operator-site-catalog) lists reviewed releases at `GET /api/v1/admin/service/{id}/media-catalog/releases`. A signed-in provider manager can POST a `releaseId` to `/api/v1/admin/service/{id}/media-catalog`; repeats return the original operation. The same route's GET lists operation state. A provider manager can DELETE `/api/v1/admin/service/{id}/media-catalog/{mediaId}` to remove an unused import and its verified file, or to clear a settled failed import. Rows without an import record cannot be deleted. Only ready imports with a separate exact-artifact licence acknowledgement are visible to customers.

Choose a complete `hardware` pair from the selected provider's `GET /api/v1/project/{id}/media/capabilities` → `data.installHardware`. Do not infer profile support from an upload, a firmware name or the API level. A missing or empty list means installation is unavailable. See [ISO hardware profiles and quota](customer-iso.md#hardware-profiles-and-quota).

The header says nothing about the release, which a project token cannot read. It is absent for an anonymous caller and
on an answer that refuses the credential itself: a `401`, the `403` of an organization's sign-in rules, and the `403`
or `404` a project token gets outside its project or its routes. A change that raises the level adds its row here in
the same pull request (`apiLevel`, `internal/server/server.go`).

### Managed Vault irreversible KV actions

Both actions use `/api/v1/project/{id}/vault` with the usual `serviceId` and
`location` query parameters. They require an interactive `vault:admin` session,
not a project token, personal access token or MCP call. Use JSON; responses are
not cached.

- `POST /destroy`: send `path`, `itemId` from `GET /versions`, `version`, and
  `confirmation` equal to `<path> <version>` (one space and the decimal version
  number). Returns `data.version`. It does not release the paid path.
- `POST /forget`: send `path`, `itemId` from `GET /versions`, and `confirmation`
  equal to the path. Returns `data.forgotten: true` after the metadata is gone
  and the quota slot is released. An old item ID does not match a replacement
  at the same path. Older snapshots may still contain the secret. If the call is
  interrupted, the region refuses Vault requests until maintenance finishes the
  removal (every 15 minutes).

### Managed Vault application logins

Under `/api/v1/project/{id}/vault`, a signed-in customer with `vault:admin` manages scoped logins for workloads. The `serviceId` and `location` query parameters are required. Personal access tokens, project tokens and MCP cannot use these routes.

- `GET /approles` returns `data.logins` and `data.canCreateApp`. It never returns a credential. A login shows `lastUsedAt` (the last sign-in), `replacedBy` on the old login of a pair, `canReplace` when a replacement is possible now, the generated `policy`, and `creatorDeparted: true` when the creator no longer belongs to the organization. Departure does not disable the project’s login; rotate it if needed.
- `POST /approles` takes `name`, `path`, optional `days` (1 to 365, default 90), and an optional `grant` object. It also requires `vault:read` and `project:cloud_resource:api_access`; `update` and `encrypt` require `vault:write`. The answer has `roleId` and `secretId`, once.
  - Omit `grant` for read-only access to one existing KV secret.
  - `{"kind":"kv-path","read":true}` or `{"kind":"kv-path","update":true}` grants read, update, or both on one existing secret. No LIST is granted.
  - `{"kind":"kv-prefix","read":true,"list":true,"update":true}` grants any selected capabilities below `path`, a non-root directory without a trailing slash. `list` starts at that directory, not its parent; read and update cover descendants, not a secret at the directory name itself.
  - `{"kind":"transit","encrypt":true,"decrypt":true}` grants either or both operations for the existing key named in `path`.
- `POST /approles/preview` takes the same body and checks the same rights, but only renders `data.policy`. It does not create a login or check that the target exists. The service verifies this generated ACL when it installs the login.
- `POST /approles` with `kubernetes: {clusterId, namespace, serviceAccount}` grants the same scoped access to one service account instead and also requires `project:cloud_resource:manage`. `clusterId` is the resource ID of a managed cluster of the project in the location of the Vault. The portal records which cluster, namespace and account it found there. The answer is the login with `kubernetes.role`, `kubernetes.audience` and `kubernetes.vaultNamespace`, which are not credentials and stay in the list. The workload [logs in](#managed-vault-workload-endpoint) with a token of that account.
  - With a grant that reads one exact KV path (no `grant`, or `kv-path` with `read`), optional `kubernetes.fields` is an array of 1–64 distinct KV field names, for example `["username","password"]`. It defaults to `["value"]`. The names select what External Secrets Operator (ESO) copies, not what the login can read. With any other grant, `fields` answers `400`. The portal does not read the values to check field names.
  - For such a grant, only the creation response includes `data.kubernetes.esoYaml`: a YAML string containing a namespaced `SecretStore` and `ExternalSecret` for the enrolled account and path. Each field is copied to a key of the same name. Other grants get no YAML. The portal does not apply either object. See the [ESO runbook](managed-vault-kubernetes-eso-reference.md).
- `POST /approles/{loginId}/replace` with `{"overlapHours":0}` to `{"overlapHours":24}` replaces the credential of an active login that has a SecretID, with the same rights as creating one. It issues a new login with the name, grant and lifetime in days of the old one, and answers like `POST /approles` plus `previousExpiresAt`. The old credential and its sessions stop at that time, which is never later than the expiry they had; with `0` they stop now. The pair counts as one of the 20 logins. While the old credential still works, another replacement of the name answers `409`, and so does a login for a Kubernetes service account.
- `POST /approles/{loginId}/revoke` accepts `{}` and ends either kind with its sessions.

A binding holds 20 logins of both kinds together. A name that is in use answers `409`; a path, cluster, namespace or account that does not exist answers `404`. A login bound to an exact secret or key does not pass to a replacement item of the same name. Directory grants cover later committed descendants. A login does not pass to a recreated namespace or service account.

### Managed Vault command line token

The request is under `/api/v1/project/{id}/vault` with the `serviceId` and `location` query parameters. It needs a signed-in customer with `vault:read` and `project:cloud_resource:api_access` and a location whose workload endpoint is ready. Personal access tokens, project tokens and MCP are refused. The answer is the only copy of the token and is never stored.

- `POST /token` issues one token for the OpenBao command line. The body is `{}`, or `{"write":true}` to ask also for the write right, which is given only if you have `vault:write`. `data` has `token`, `namespace`, `expiresAt`, `write` and `sessionId`. The token ends after one hour or with the access token of the request, whichever is first: at most five minutes with the shipped Keycloak settings. It cannot be renewed and never has administration rights. Each use checks your current rights again. Revoke it earlier with its `sessionId`, see below. You can have five open tokens per Vault; one more answers `429`. A `503` means that no token was delivered.

### Managed Vault sessions

Under `/api/v1/project/{id}/vault`, both session operations require a signed-in customer with `vault:admin`, the selected `serviceId` and `location` query parameters, and a ready Vault binding. Personal access tokens, project tokens and MCP cannot manage sessions.

- `GET /sessions` returns `data.sessions`: unexpired native sessions for the current namespace. Each entry includes an opaque `id`, `kind` (`app` or `human`), `principal` (application login ID or user subject), `expiresAt` and `blocked`. The two kinds share a limit of 100 per binding.
- `POST /sessions/{sessionId}/revoke` accepts `{}` and returns `data.id` after cleanup. Use the public session ID, not a bearer or accessor. The portal blocks the session before contacting Vault. If the response is uncertain, refresh the list. A blocked session cannot be used; cleanup is retried by maintenance or by repeating the request for that ID. Revoking a session does not disable its login.

### Managed Vault workload endpoint

The address of `vault.host` serves OpenBao clients: the Agent, the `bao` command line and libraries with the same HTTP API. It is not part of the project API and takes no portal credential. Every request needs `X-Vault-Namespace` with the namespace of the project, with or without a final slash. All but a login or sign-in need `X-Vault-Token`. Each request checks the current login, or the current rights and sign-in rules of the person, again. Unknown, expired or blocked sessions and unknown workload logins are refused before they consume the project request budget. Each replica lets up to four native requests per binding hold or wait for the project lock at once. Additional requests that pass the rate limit wait for a slot. Waiting for a slot and acquiring the project lock share a five-second deadline. If this deadline expires or the shared project rate limit is exceeded, the endpoint returns `429`; retry with backoff.

| Request | Answer |
|---|---|
| `POST` or `PUT /v1/auth/approle/login` with `role_id` and `secret_id` | A token for at most five minutes. It cannot be renewed: log in again. |
| `POST` or `PUT /v1/auth/kubernetes/login` with `role` (the login ID) and `jwt`, at most 8 KiB | The same, for the enrolled service account. `jwt` is a token of the account for exactly the audience of the login. The portal asks the enrolled cluster to review it at each login. `503`: that cluster or Vault does not answer. |
| `POST` or `PUT /v1/auth/oidc/oidc/auth_url` with `redirect_uri` and optionally `role` (`reader`, the default, or `writer`) and `client_nonce` | `auth_url`, the address where a person signs in. `redirect_uri` is `http://localhost:8250/oidc/callback` or the callback of the OpenBao console on this host. `404`: your operator has not switched sign-in on. |
| `GET /v1/auth/oidc/oidc/callback` with `state`, `code` and the same `client_nonce` | A token of that person for at most one hour. It cannot be renewed. A state works once, within ten minutes and in its own namespace. `403` covers a used or unknown state, an account that the sign-in rules refuse and a person without the right. A person can have five open tokens per Vault; one more answers `429`. |
| `GET /v1/secret/data/{path}`, optionally `?version=N` | One live version, subject to the workload’s KV read grant. |
| `GET /v1/secret/metadata/{path}` | Versions with their times and state, for the token of a person only |
| `GET /v1/secret/metadata?list=true` or `/v1/secret/metadata/{directory}?list=true`, with or without a slash before the `?` | Names in one directory. A workload needs `list` on that directory or an ancestor prefix covered by its grant; it cannot list above its prefix. |
| `POST` or `PUT /v1/secret/data/{path}` with `data` and `options.cas` | `version`, the new one. `data` holds strings only. `cas` is required: `0` creates the secret, else it is the current version. |
| `POST` or `PUT /v1/secret/delete/{path}` or `/v1/secret/undelete/{path}` with `versions` | `204`. The list names one version. |
| `POST` or `PUT /v1/transit/encrypt/{key}` with `plaintext` in base64 | `ciphertext`. The key must exist: this request never creates one. |
| `POST` or `PUT /v1/transit/decrypt/{key}` with `ciphertext` | `plaintext` in base64 |
| `GET /v1/sys/internal/ui/mounts/secret` or a path below it | The KV version 2 mount, which clients ask for before they use it |
| `GET /v1/auth/token/lookup-self` | The policy name and the end of the token |
| `POST` or `PUT /v1/sys/capabilities-self` with `path` or `paths` (at most 32) | What the token can do at each path through this endpoint |
| `POST` or `PUT /v1/auth/token/revoke-self` | `204`. Ends this token, not its login |

If your operator serves the browser console of OpenBao, `GET /ui/…` on this address gives its static files, without a token or namespace. Three more `GET` requests of that console then answer: `/v1/sys/health` with the query that it sends, `/v1/sys/seal-status`, and `/v1/sys/internal/ui/mounts`, which names the sign-in method, or the engine `secret/` for a valid token. The answers before a sign-in are the same for every namespace. Otherwise all of them answer `404`.

Workloads can update committed secrets within their grant with a nonzero `cas`, or encrypt and decrypt on their granted key. They cannot create secrets, delete versions or manage keys. For people, KV changes and encryption need a token issued with `write`, and the person must still have `vault:write`. They share the rate, the limits of the project and the audit log with the console. Two writers with the same `cas`, or for the last free secret, have one winner; the other one gets `409`. When the location is short of space or has no fresh backup, a write answers `503` with the error `this vault takes no new data at the moment`, and reads go on.

A body is JSON of at most 64 KiB, with `Content-Type: application/json` or none; unknown members answer `400`. Any other route, method or query answers `404`: no `PATCH`, permanent deletion, key management, token renewal, wrapping, leases, other mounts or namespaces. `403` covers an unknown, ended or revoked token and a path or change outside its grant. Retry `429` and `503` with a delay. After an unclear answer to a write, read the version history first.

### ISO server networking

For a Proxmox server detail, `data.server.capabilities.ejectMedia` is present when a disc is attached or a disc is still reserved for that server, regardless of whether the media offer is open. Its `available` flag and optional `reason` describe whether the server can eject it now.

An ISO server's `data.server.guestInstallNetwork`, when available, lists its adapters by slot (`net0`, `net1`, …). Each item has `slot`, `role` (`private` or `public`) and `mode` (`dhcp`, `static` or `unknown`), plus `mac` when known. Static settings include `address` and the integer `prefix`, and may include `gateway` and a `dns` array. `mtu` is present only when known. A missing gateway is not a default route. These are manual settings, not a report of guest state.

The entries in `data.server.addresses` on an ISO server have `source: "reserved"` for configuration fallback or `source: "guest"` for an address reported by the guest agent. Both can appear on the same server. A guest report replaces a reservation only when the address and the adapter's MAC both match. `addressMode: "reserved"` means no guest-reported addresses are shown, even if the agent device has been enabled. `ATTACH_PUBLIC_NETWORK` and `DETACH_PUBLIC_NETWORK` return `data.result.rebootRequired: false` for ISO servers; apply the network change in the guest manually.

### Networks with your own gateway server

On a Proxmox provider that offers it, a server of the customer can be the router and firewall of a network. Check two
things before you send the fields below:

- **The API knows them.** Wait until every replica answers with [API level](#api-level) 10 or higher. An older one ignores
  the fields and makes an ordinary network or server. The header speaks only for the API process that answered. Servers are
  built by a job, and during an upgrade an old API pod that answers no more requests can still take that job. Only the
  operator can see this: the upgrade is complete when all old API pods have ended, and the operator allows such gateways
  only after that. Step 2 has the check for a client.
- **The provider offers it.** `features` of `GET /api/v1/init/{projectId}` lists `customerGateway` under the ID of each
  provider where the operator allows such gateways and that also offers ISO installs and a public network. This route needs
  a signed-in member of the project: a project token gets `404`. With a token, read `installEnabled` and the public networks
  of the provider (below). Whether the operator allows such gateways shows at the first create: if not, it answers `409` and
  makes nothing.

The [customer guide](../web/client/src/docs/content/guides/networks.md#own-gateway) has the steps inside the firewall software,
and [cloud integration](cloud-integration.md#networks-with-the-customers-own-gateway) what the operator does first.

The complete path. Creates go to `POST /api/v1/project/{id}/cloud`, actions to
`POST /api/v1/project/{id}/cloud/{resourceId}/action`.

**Name the provider on every create and lookup**, with the header `x-service-id: <provider id>` or `?serviceId=<provider id>`.
`GET /api/v1/project/{id}/resource-types` lists the IDs as `serviceId`. Without one, a project with several Proxmox
providers gets the first, which may not offer this. An action runs on the provider of its resource. The other IDs that the
steps need:

- `GET /api/v1/project/{id}/media?serviceId=<provider id>`: the ISO files, for `mediaId`.
  `GET /api/v1/project/{id}/media/capabilities?serviceId=<provider id>` has `installEnabled` and the `hardware` choices.
- `GET /api/v1/project/{id}/public-networks?serviceId=<provider id>`: the public networks, for step 3.

1. Make the network. `cidr` is optional, as for every network.

   ```json
   {"type": "NETWORK", "data": {"name": "edge", "gatewayMode": "customer"}}
   ```

   The `200` has the row: `data.network.gatewayMode` is `customer`, and `data.network.gateway` is the first address of the
   range, for example `192.0.2.1` in `192.0.2.0/24`. `snat` and `dhcp` are `false`. A row without `gatewayMode` is an
   ordinary network.

2. Make the gateway server: an [ISO install](customer-iso.md#install-a-server) with `gateway: true`, on that network.

   ```json
   {
     "type": "SERVER",
     "data": {
       "name": "firewall",
       "flavorId": "small",
       "networkIds": ["<network id>"],
       "gateway": true,
       "source": {"type": "media", "mediaId": "0123456789abcdef01234567"},
       "hardware": {"profile": "bios", "compatible": false},
       "rootVolume": {"sizeGiB": 32, "type": "standard"}
     }
   }
   ```

   The `202` has the row in `BUILD`, without `data.server.gateway`: read it until it is `ACTIVE`. `data.server.gateway` is
   then `true`. **If it is missing, stop here:** an old API pod built the server, and it is not a gateway, even if it has the
   gateway's address. Delete it, and create it again when the operator confirms that the upgrade is complete. Do the same when
   the create ends in `ERROR` during an upgrade. The gateway server has the network's gateway address on `net0` and no
   default route there. The role cannot be added to a server or taken from it later. An image made from the server is an
   ordinary image.

3. Give it a public address: `{"action": "ATTACH_PUBLIC_NETWORK", "data": {"networkId": "<public network id>"}}`. Read the
   server again: `data.server.guestInstallNetwork` has the settings of both cards ([fields](#iso-server-networking)).
   **The entry of `net1` must have a `gateway`.** The operator can offer a public network without one: `customerGateway` and
   the list of public networks do not show this, and the attach succeeds. Without it the guest has no way to the
   internet. Send `{"action": "DETACH_PUBLIC_NETWORK", "data": {}}`, then attach another public network, or ask the operator
   for one with a working IPv4 gateway.

   The server's security groups count for this card (`net1`) alone, also when it was attached later. The card can send only
   from its one address, so the guest has to do NAT.
4. Install the firewall software in the console of the server and give the cards those settings.
5. `{"action": "STOP"}`, then `{"action": "EJECT_MEDIA", "data": {}}` once the server is stopped, then
   `{"action": "START"}`.
6. Make the other servers as usual, without `gateway`:

   ```json
   {
     "type": "SERVER",
     "data": {"name": "web-1", "flavorId": "small", "imageId": "<image id>", "networkIds": ["<network id>"]}
   }
   ```

   Each gets a fixed address, and the gateway's address as its default route and DNS server. Do not attach a public network
   to a server that must go through the gateway: `ATTACH_PUBLIC_NETWORK` is not refused there, and it moves the server's
   default route to its own public card, past the gateway and its firewall. The API does not wait for the
   gateway and does not know whether it forwards: until then these servers have no internet.

What is refused:

| Request | Status | When |
|---|---|---|
| `NETWORK` create | `400` | `gatewayMode` is neither `platform` (the same as leaving it out) nor `customer` |
| `NETWORK` create, `customer` | `400` | `snat` or `enableDhcp` is `true` |
| | `409` | The provider does not allow it, its firewall is not enforcing, its default zone in Proxmox is not an EVPN zone without DHCP, or its settings changed during the create |
| `ADD_SUBNET`, `REMOVE_SUBNET`, `SET_SNAT` on such a network | `409` | Always |
| `SERVER` create with `gateway` | `400` | The value is not a boolean |
| `SERVER` create, `gateway: true` | `409` | The provider does not allow it, or the network already has a gateway server |
| | `400` | No ISO in `source` (an image or `import`), `egressPolicy: deny`, or the network has no gateway of its own |
| `SET_EGRESS_POLICY` on a gateway server | `409` | Always: its outbound rules belong in the firewall software |
| Load balancer, Kubernetes cluster, or server import on such a network | `400` | Always |
| GitHub runner pool on such a network | `409` | Always |
| `DELETE` of the network | `409` | A server is still on it, the gateway included |

Two creates of a gateway at the same moment can both answer `202`. One of them then ends in `ERROR`, with
`This network already has a gateway server` in `data.server.fault.message`.

When the operator switches the offer off, the flag goes and new networks and gateways of this kind are refused. Those that
exist go on: you can still add servers, attach and detach the public address, and delete them.

### Access grants

Use a customer session or a personal API token. Project tokens and service accounts cannot manage grants.
Choose the path for the [scope and level](auth.md#access-grants) you want:

| Path | Required permission | `GET` result |
|---|---|---|
| `/api/v1/organizations/{id}/grants` | `organization:manage_members` | Organization-wide grants. With `?all=true`, owners and admins also see grants on every project. |
| `/api/v1/project/{id}/grants` | `project:manage_members` | This project's grants. Callers who also manage organization members see organization-wide grants marked `inherited: true`. |

`GET` returns `data` and `paging` (`limit`, `offset`, `total`), newest grants first, including expired ones.
`POST` to either path creates or replaces the grant for that principal at that scope, keeping its `id`:

```json
{"principal":{"type":"user","id":"member-sub"},"level":"read","expiresAt":"2030-06-30T17:00:00Z"}
```

Use a member's `sub` for `user` or an organization group ID for `group`. Choose `read`, `manage` or `full`.
Omitting `expiresAt` gives access without an end, even on replacement. If supplied, it must be a future
RFC 3339 time. Invalid bodies return `400`. `data` contains the saved grant: `id`, `principal` (including
`name` and, for a user, `email`), `level`, `projectId` if applicable, optional `expiresAt`, `expired`, `madeBy`
and `createdAt`. `DELETE` at the same path plus `/{grantId}` returns `{}`. Remove inherited grants at the
organization path, not the project path.

`POST` requires `access.grants` and the level's permissions without grants. Organization-wide access also
requires visibility of every project by role. Giving yourself access directly or through your group returns
`403`. An unknown principal or a grant at another scope returns `404`. A suspended or deleting project
refuses `POST` with `409`, as does a new grant over the organization's limit of 200, including expired grants.
Listing and removal still work when creation is disabled.

### Shared servers

To share a single server, `POST /api/v1/project/{id}/grants` with its **resource ID**, not its VM number:

```json
{"principal":{"type":"group","id":"grp_support"},"resourceId":"server-resource-id","level":"operate","expiresAt":"2030-06-30T17:00:00Z"}
```

Only `read` and `operate` accept a `resourceId`. `operate` requires the giver to hold both read and manage
and cannot be used without a server. An empty or null ID, an invalid level or a server on the organization
grant path returns `400`. The server must belong to this project and use Proxmox. A missing server, a
pending creation or migration, a Kubernetes machine or a load balancer appliance returns `404`.
Grant responses include `resourceId` and the current `resourceName`. Remove a server grant with
`DELETE /api/v1/project/{id}/grants/{grantId}`.

Use a customer session or personal API token, not a project token or service account:

| Method and path | Result |
|---|---|
| `GET /api/v1/shared-servers` | `data` and `paging` for up to 200 distinct servers shared directly or through groups. |
| `GET /api/v1/shared-servers/{resourceId}` | One server in `data`. |
| `POST /api/v1/shared-servers/{resourceId}/action` | `operate` only. Send exactly `{"action":"START"}`, `{"action":"STOP"}` or `{"action":"REBOOT"}`. Success returns `{}`; read the server again for status. |

Both reads return only `id`, `name`, `status`, `addresses` (an array of IP strings), `vcpus`, `memoryMB`,
`diskGB`, `projectName`, `organizationName`, `level` and optional `expiresAt`. Status and size come from
inventory. If grants overlap, the strongest current level and its end time are shown. No active server
grant means `404`. A viewer's power request returns `403`; other actions or extra fields return `400`
for an operator. Suspension allows only `STOP`. A rebuild or pending deletion blocks power changes (`409`).

### Project tokens

Use a signed-in customer session for these three routes. You must have access to the project. No API token can manage these tokens.

| Method and path | Result in `data` |
|---|---|
| `POST /api/v1/project/{id}/access-tokens` | Token details and `token`, the secret. Save it now: it is never returned again. |
| `GET /api/v1/project/{id}/access-tokens` | Your own tokens in this project, newest first, without secrets. |
| `DELETE /api/v1/project/{id}/access-tokens/{tokenId}` | `{}`. The token stops working at once. Use the `id` from the list, not the secret. |

Example request body for `POST`:

```json
{"name":"inventory","level":"read"}
```

`name` is 1 to 100 characters. `level` is `metrics` (when enabled), `read`, `manage` or `full`. You must hold all the cloud resource permissions
of that level. Optional `expiresAt` is a future RFC 3339 timestamp within the operator's limit (default 365 days).
Without it, the token lasts 90 days or the operator's limit, whichever is shorter. You, or a service account, can have
at most 50 valid tokens in a project; another one answers `409` until one is revoked or expires. The details are `id`, `name`, `hint`,
`projectId`, `level`, `principal` (`type: user` and `id`), `madeBy`, `source` (`session`), `createdAt`, `expiresAt` and,
after a successful project request, `lastUsedAt` (updated at most once a minute). Refused requests and listing MCP tools do not count.

Send `Authorization: Bearer pct_…` to a [permitted resource route](auth.md#project-tokens) or `POST /mcp`.
Another project gives the same response as for a nonmember: `404`, or `403` for the event stream. Project dashboard,
search, pricing, project invitation and affiliate routes return `404` even in the token's own project for `read`, `manage` and `full`.
A `metrics` token gets `403` on every other route of its project and cannot run MCP tools. A request beyond the level or to an account
or organization route returns `403`. An expired or revoked token returns `401`; a failed lookup returns `503`.

### Project metrics

Point your Prometheus at `GET /api/v1/project/{id}/metrics` over HTTPS, one target per project. Scrapes are free.
The values describe the portal's last known state, not a service guarantee. A scrape never contacts a provider.

When the operator [enables project metrics](configuration.md), `GET /api/v1/init/{projectId}` includes `data.projectMetrics: true`.
The public `GET /api/v1/platform-configuration/default` has the same field, which the console reads to show its guide without a session.
Create a [project token](#project-tokens) with `{"name":"prometheus","level":"metrics"}` and use the returned `token` as the bearer.
Use a [service account](#project-service-accounts) with level `read` for monitoring that should continue when the issuer leaves.
`metrics` requires `project:cloud_resource:read` and grants only the scrape. `read`, `manage` and `full` tokens can also scrape.
When the switch is off, an authorized scrape returns `404`, creating a `metrics` token returns `403`, and you can still list and revoke tokens. A missing or invalid bearer still returns `401`.
Suspended projects still serve reads but refuse new tokens. Scrapes stop when deletion is scheduled.

The response is Prometheus text (`text/plain; version=0.0.4; charset=utf-8`), not JSON. All series are gauges.
Resource labels are `project_id`, `resource_id` (the API row ID), `region` and `type` (`server`, `database`, `cluster` or `load_balancer`).
The `proxcloud_server_*` series and `proxcloud_sample_timestamp_seconds` have no `type`.

| Series | Meaning |
|---|---|
| `proxcloud_resource_info` | `1` with the additional label `name` (up to 128 characters, without control characters). |
| `proxcloud_resource_state` | `1` with `state` set to `running` (ACTIVE, READY), `stopped` (SHUTOFF, PAUSED, SUSPENDED, DOWN), `error` (ERROR, DEGRADED) or `other`. |
| `proxcloud_database_disk_used_ratio` | Disk usage as a fraction of capacity for supported databases with a current reading. |
| `proxcloud_cluster_nodes_desired`, `proxcloud_cluster_nodes_ready` | Cluster worker target and observed ready count, respectively. The target sums configured sizes for fixed groups and MachineDeployment target sizes for autoscaled groups. Missing counts omit the corresponding series, including the target on older cached rows until the next cluster sync. |
| `proxcloud_server_cpu_usage_ratio` | CPU use of a running server, from 0 to 1 of all its vCPUs. |
| `proxcloud_server_vcpus` | vCPUs of a running server. |
| `proxcloud_server_memory_used_bytes`, `proxcloud_server_memory_total_bytes` | Memory in use as Proxmox reports it, and the memory of the server. Without a guest agent or a balloon driver in the guest, the used figure includes the guest's cache. |
| `proxcloud_server_uptime_seconds` | Time since the server started. |
| `proxcloud_sample_timestamp_seconds` | Unix time of the reading, with `source="database"` (disk) or `source="server"` (CPU, memory and uptime). |
| `proxcloud_truncated` | `1` if more than 2,000 rows match, otherwise `0`, including for an empty project. No labels. |

The API takes the first 2,000 rows of the four types in ID order. It skips pending creates and migrations, moves in progress
and load balancer appliances. Cluster machines remain visible. Missing or stale readings are absent, not zero.
Server figures are at most about a minute old. They are absent for a server that does not run, for one whose last reading is over
five minutes old (as in a suspended project), and when the operator does not run the scheduled jobs. If server sample storage could not be prepared at startup, the next state sync retries it without requiring an API restart.
Each API replica allows 10 scrapes a minute per token (otherwise per subject), burst 5. On `429`, wait for `Retry-After` seconds.
Each replica can read and format eight scrapes at once. A ninth gets `503` with `Retry-After: 5` while all eight slots are busy.
A failed read or a five-second read timeout gives `503`. Only the server figures are left out on their own when they cannot be read. The API releases the slot before writing the response and allows five seconds for the write.

### Project service accounts

Use a signed-in session with `iam:manage` in the project. Under `/api/v1/project/{id}/service-accounts`:

| Method and suffix | Result in `data` |
|---|---|
| `POST` | Create an account with `name` and `level` (`read`, `manage` or `full`). You must hold that level. `metrics` is only a token level. No secret is issued. |
| `GET` | List accounts. Before removing a member, use `?tokenMadeBy={sub}` to find accounts with unexpired access tokens, unexpired registry tokens, or sandbox keys that member issued, or workloads they added. Accounts that are switched off are included: their workloads work again when the account is enabled. |
| `PATCH /{accountId}` | Set `disabled` to `true` or `false`. Disabling revokes all credentials. Enabling requires the account's level and does not restore credentials. |
| `DELETE /{accountId}` | Delete the account and revoke all its credentials. |

Use the three [project token](#project-tokens) operations under `/{accountId}/access-tokens` instead of your own list.
Both you and the account must hold the requested level. The principal is `service_account` with the account ID.
`madeBy` names the person who saw the secret. To replace a token, issue a new one, switch the job over and revoke the old one.

Service accounts can also own registry logins and sandbox API keys. To issue one, you must also hold the cloud
resource permissions it grants. Under `/{accountId}`:

| Method and suffix | Result in `data` |
|---|---|
| `GET /registry/tokens` | List the account's registry tokens without secrets. |
| `POST /registry/tokens` | Issue `{name, push, expiresAt?}` as for a [member's registry token](#container-registry-tokens), including the registry choice. A `read` account can pull only; pushing requires `manage` or `full`. |
| `DELETE /registry/tokens/{tokenId}` | Revoke a registry login by ID. With several registries, send `x-service-id`, `?serviceId=` or `?location=`. |
| `GET /sandbox-api-keys` | List the account's sandbox API keys without secrets. |
| `POST /sandbox-api-keys` | Issue a key with an optional `name`. The project must have a sandbox provider. Use the key as `E2B_API_KEY`. A `read` account can list sandboxes but cannot start or change them, or get credentials for running commands or uploading template files. |
| `DELETE /sandbox-api-keys/{keyId}` | Revoke a sandbox API key by ID. |

The responses identify the owner with `kind: service_account` and `serviceAccountId`, and the issuer with `madeBy`.
Use `x-service-id` or `?serviceId=` to select a provider when there are multiple choices. The secret is returned once.
These credentials keep working when the issuer leaves, and do not use member sign-in rules. Turning off new project tokens
also stops new service account logins from being issued; existing ones can still be used and revoked.
Disabling or deleting the account, moving its project to another organization, or deleting the project revokes them.
They cannot be used while project deletion is scheduled. A registry pass already issued can last up to five minutes.
Wait until every API replica is upgraded before using these logins. Older replicas do not accept them.

### Workload identity

A pod in a managed Kubernetes cluster of the project or a GitHub Actions workflow can act as a service account without a
stored ProxCloud key. It exchanges its identity token for a project token valid for one hour. The operator switches this
on ([configuration](configuration.md)); `access.workloadIdentity` in `GET /api/v1/init/{projectId}` says whether it is on.

Use a signed-in session with `iam:manage` in the project to manage rules, under
`/api/v1/project/{id}/service-accounts/{accountId}/workloads`:

| Method and suffix | Result in `data` |
|---|---|
| `POST` | Create a Kubernetes rule from `{"kind":"kubernetes","clusterId":"…","namespace":"shop","account":"web"}` or a GitHub rule from `{"kind":"github","repository":"owner/name","branch":"main"}`. `clusterId` is the cluster's resource ID and `account` is the Kubernetes service account. GitHub's `branch` defaults to `main` if omitted; it must be 1–255 characters without whitespace, control characters, or `*`. You must hold the level of the ProxCloud account that the workload gets. `409`: the account is switched off or has the level `full`, the rule exists, or the account already has 20. |
| `GET` | The rules, newest first: `id`, `kind`, the fields for that kind, `clusterName` (Kubernetes only), `audience`, `tokenUrl`, `madeBy`, `createdAt`, and `lastUsedAt`, `lastRefusedAt` and `lastRefusal` once there is something to tell. |
| `DELETE /{ruleId}` | Remove the rule and revoke the tokens it gave. Also possible while the switch is off. |

`tokenUrl` is the full address of the exchange: on the API URL that the operator configured, else on the host of the
request that you sent. The workload must be able to reach it over HTTPS.

Anybody who may create pods in the rule's namespace can act as the account. For GitHub Actions, anybody who can push to
its configured branch can act as the account. Protect that branch. GitHub repository names match without regard to case;
branches match exactly. Only `push`, `workflow_dispatch`, and `schedule` on a branch are accepted. The first successful
exchange pins the repository ID, so deleting and recreating the repository under the same name does not transfer access.
Delete and recreate the rule if you intend to trust the replacement repository.

`POST /api/v1/iam/token` is the exchange ([RFC 8693](https://www.rfc-editor.org/rfc/rfc8693)). It takes no other
credential and no JSON, but a form (`application/x-www-form-urlencoded`) of at most 32 KiB with each field once:

| Field | Value |
|---|---|
| `grant_type` | `urn:ietf:params:oauth:grant-type:token-exchange` |
| `subject_token` | The pod's Kubernetes token or the workflow's GitHub Actions identity token, requested for the `audience` of the rule and no other |
| `subject_token_type` | `urn:ietf:params:oauth:token-type:jwt` |
| `audience` | The same `audience` of the rule |

The answer is plain OAuth JSON without the `data` envelope: `access_token` (a [project token](#project-tokens) with the
level of the account), `issued_token_type`, `token_type` (`Bearer`) and `expires_in` (`3600`). Errors are
`{"error":"…","error_description":"…"}`:

| Status and `error` | Meaning |
|---|---|
| `400` `invalid_request` | The token was not accepted, or there is no such rule. Both have the same text: read `lastRefusal` of the rule for the reason (recorded at most once a minute). Only a malformed form says what is wrong with it. |
| `429` `temporarily_unavailable` | More than 60 requests a minute from one address, or 30 for one rule from one address. Each API replica counts for itself. |
| `503` `temporarily_unavailable` | The token could not be checked, for example because the cluster did not answer or the API cannot fetch a needed signing key from GitHub. Try again. |

An account can have 200 valid tokens from workloads. They do not count toward its 50 project tokens and are not in that
list. Removing the rule, switching the account off or deleting it, and moving or deleting the project end them at once.
Turning the operator's switch off stops new exchanges only. A move to another organization also removes the rules.

### Operator ISO recovery

Both routes require a signed-in operator with `admin:service:manage`. See [Recover an interrupted ISO copy](customer-iso.md#recover-an-interrupted-iso-copy) before resolving a lost reply.

- `GET /api/v1/admin/service/{id}/media-attempts` lists pending copies and removals in `data`, including the original file, destination, task scope and storage fingerprints. It does not return source URLs or raw task IDs.
- `POST /api/v1/admin/service/{id}/media-attempts/{mediaId}/resolve` takes `{projectId, attempt, clusterKey, backing, outcome}`. Use the exact diagnostic fields and the inspected `outcome`: `present` or `absent` for a `checking` row, or `gone` for a `checking` or `deleting` row whose original storage is permanently lost. Writing off a `checking` row requires confirming the loss on the original cluster and clearing the local staging hold. If a node hosting a local store was lost, it must be removed from the cluster and the storage definition deleted. The API skips tasks only on nodes confirmed removed; a known task on a current node must be stopped, or if the task ID is unknown, all current nodes must be online and idle. `gone` removes the row (`state` is `deleted`), releases its quota, and ends any storage charge. `200` returns `{id, state}` in `data` and records the decision. Wrong scope returns `404`; busy, changed or unverified operations return `409`. No copy or file deletion is submitted.

### Operator one-click app offers

- `GET /api/v1/admin/apps` (`admin:service:read`) returns the release catalogue in `data`. Each app has `name`, `title`, `summary`, `version`, `stability`, `licences`, `downloads`, `needs`, `roles`, `enabled`, and `providers`. Each role has `name`, `image`, `size` (`vcpu`, `memoryMiB`, `diskGiB`), `public`, and `certificate`. Each Proxmox provider entry has `serviceId`, `name`, `missingImages`, and `unreachable`. Providers are checked in parallel for up to five seconds. `unreachable: true` means image availability is unknown, not that every image is missing.
- `PUT /api/v1/admin/apps/{name}` (`admin:service:manage`) takes `{"enabled": true}` or `{"enabled": false}` and returns `200` with `data.enabled`. A missing or non-boolean `enabled` returns `400`; a name not in this release returns `404`. Successful writes are audited; the latest write wins. Turning an offer on does not require images to be available. Turning it off stops new installs, not changes to or deletion of installed apps.

See [One-click apps](cloud-integration.md#one-click-apps) for operator setup.

### Operator reverse zones

See [Reverse zones](cloud-integration.md#reverse-zones) for setup and safe removal. These routes are under `/api/v1/admin/reverse-dns` and appear in `x-admin-paths` in `/openapi.json`.

| Route | Permission | Response in `data` |
| --- | --- | --- |
| `GET /networks` | `admin:service:read` | `{networks, dnsServers}`: Proxmox public networks and PowerDNS providers (`id`, `name`). |
| `PUT /networks/{serviceId}/{networkId}` | `admin:service:manage` | Updated network. Send `{"on":true,"dnsServiceId":""}` to use public resolvers. |
| `GET /requests` | `admin:service:read` | Array of `{zone, contact, nameServers, text, requests}` groups based on the last DNS checks. No DNS queries. |
| `POST /requests/asked` | `admin:service:manage` | Array of `{id, revision, askedAt}` for the requests marked as sent. |
| `GET /zones` | `admin:service:read` | Array of zone views |
| `POST /zones/check` | `admin:service:manage` | Current holder, `names`, `incomplete`, and delegation `text` and `lines`. Does not write. |
| `POST /zones` | `admin:service:manage` | Created or previously completed zone view. Incomplete or conflicting inventory returns `409` with `errors.details.incomplete`. |
| `POST /zones/{id}/check` | `admin:service:manage` | Zone view after checking delegation and, when due or ready, comparing PTRs. |
| `DELETE /zones/{id}` | `admin:service:manage` | Empty success envelope. Returns `409` if live, still delegated here, or a safe handoff cannot be verified. |

A network has `serviceId`, `serviceName`, `networkId`, `name`, `cidr`, `on`, `dnsServiceId`, `names` (count) and `eligible`. The switch defaults to off. Omit `dnsServiceId` to retain the current resolver choice. `400` means the pool is private, shared, unusable or overlaps another enabled pool on the same service, or the selected PowerDNS provider or its `ownershipResolvers` is invalid. An unknown Proxmox service or network returns `404`, except that a stored switch for a removed network still accepts `on:false`. Send `{"on":false,"dnsServiceId":""}` to release its resolver provider. Changing a referenced resolver provider while it serves a reverse zone returns `409`. Turning off a network leaves names removable.

Each request has `id`, `revision`, `ip`, `action` (`SET` or `REMOVE`), `name`, `current` (last public pointers), `reverseName`, `since` and, when available, `projectId`, `projectName` and `askedAt`. Send `{"ids":[{"id":"svc/192.0.2.7","revision":3}]}` to mark 1–500 requests as sent. Use the revision from the copied text's request list. Multiple lines for one address can share it. Missing revisions or a list outside these bounds return `400`. Unknown, changed or completed requests are skipped. When a `SET` joins or follows a `REMOVE` for the same address, the revision changes and `askedAt` is cleared, so the new line is never shown as sent before it was. No mail is sent.

Preview and create take `{block, zone, dnsServiceId, serviceId, networkId}`. `zone` may be omitted for the default reverse zone name. Zone views include the block, provider and network IDs, `state` (`WAITING` or `LIVE`), `delegated`, `total`, and any `message` or `error`, plus the delegation instructions and current PTR sets. `names` entries contain `ip`, `names` and, for held addresses, the operator-only `projectId` and `projectName`. `incomplete` entries contain `ip` and `message`.

### Operator consent to direct mail

The gateway of a [mail app](#project-apps-proxmox) sends directly to other mail servers only after an operator allows it. These routes list the requests and the public addresses held back after a mail app is deleted.

- `GET /api/v1/admin/outbound-mail` (`admin:service:read`) returns `{requests, held}` in `data`, undecided requests first. Both lists are empty without apps.
  - Each request has `id` (the app), `state` (`ASKED`, `ALLOWED` or `REFUSED`), `wanted` (false when the app uses a relay), `projectId`, `projectName`, `serviceId`, `serviceName`, `appName`, `domain`, `serverId`, `uuid`, `publicIp` (the gateway), `mailboxIp`, `hostName` (the reverse name the address should have), `pointer` (the last reverse lookup, possibly empty), `note`, `by`, `askedAt` and `decidedAt`.
  - `applied` is false while the decision is not in the gateway's firewall yet. `open` is what the last completed firewall write left. With `state: "REFUSED"`, `applied: false` and `open: true`, TCP port 25 is still open.
  - Each held address has `id`, `ip`, `networkId`, `serviceId`, `serviceName`, `projectId`, `domain`, `points` (what still leads to it, `no answer` when DNS did not answer), `heldSince` and, once nothing leads to it, `clearSince`. It returns to the pool after 24 clear hours.
- `PUT /api/v1/admin/outbound-mail/{appId}` (`admin:service:manage`) takes `{state, uuid, note?}` and returns the request. `state` is `ALLOWED` or `REFUSED`; `uuid` is the one of the request. The customer sees `note`, at most 300 characters without control characters; it replaces the earlier note. The decision is stored first. If the server's host does not answer, the response is `200` with `applied: false` and the portal tries again every minute. Taking back closes new connections only. An unknown field, state or invalid note returns `400`, an unknown app `404`, and a gateway that was replaced meanwhile `409`: read the list again.
- `DELETE /api/v1/admin/outbound-mail/held/{id}` (`admin:service:manage`) returns a held address to the pool at once and answers with an empty object. Mail still sent to the old domain would then reach the next owner of the address. An unknown address, or one that is not held, returns `404`.

Both writes are audited with the app and state, or with the address given free. A decision is stored together with its audit event, so it is in the audit log also when the response is an error.

### Operator disk migrations

For setup, rollback and the beta status of ESXi, see [Move a VM from another site](cloud-integration.md#move-a-vm-from-another-site).

The `x-admin-paths` extension in `/openapi.json` lists these operator routes separately from customer `paths`.
`GET /api/v1/admin/migrations` lists copies, newest first. `GET /api/v1/admin/migrations/{id}` reads one. Both require `admin:service:read`.
For a `ready` copy, the list adds `projectInactive: true` if its original project is inactive and `providerDisabled: true` if its provider is disabled. Neither changes the copy's revision. Re-enable the project or provider before Go live. Cancel remains available.
All writes require `admin:service:manage` and `admin:project:update`. A successful write returns 202 with the record in `data`, or an array of results for Go live.

`POST /api/v1/admin/migrations` takes `serviceId`, `projectId`, `node`, `storage` (target) and `disks`, an ordered array of 1–16 distinct volume IDs such as `files:import/system.qcow2`.
Use raw, qcow2 or vmdk files already on an import store. Files must not have a backing file. The API refuses ESXi storage as a source or target. Each virtual disk may be up to 200 GiB. Do not change the files during the copy.
Set `firmware` to match the source: `bios` (default) or `uefi`. UEFI uses OVMF and keeps a separate variables disk (`vm.disks.efidisk0`) on the target store. It holds 1 GiB of disk quota while in staging. Do not include it in `disks`.
The project must be active and attached to an enabled provider. The record holds one server and its disk quota until cancellation or handover. Copies run one at a time per store, across the cluster for shared storage and per node for local storage.

`checking` and `copying` lead to `ready`: a stopped VM in the migration pool, not a running project server. Check `vm.disks` for the target volumes and `disks` for each copy task ID and result. Without a repair ISO, `repair.status` is `skipped`. Changing the provider does not turn repair on for an existing job.

**Optional Linux repair.** Download and verify the [published Linux repair CD](cloud-integration.md#set-up-the-linux-repair-cd), then put it on the provider's `config.isoStorage` (default `local`). Set `config.migration.toolISO` to its file name and `config.migration.toolISOSHA256` to its 64-digit SHA-256 in hex. Do not replace that file while a job uses it. If the node's ISO listing has no `sha256`, mount the same ISO directory read-only on every API worker at `/var/lib/proxcloud/migration/<serviceId>/<node>/<store>` (use `shared` instead of `<node>` for shared storage). The worker checks the ISO before creating the VM and again before booting the CD. A bad digest at the first check puts the job in `attention` without allocating disks.

With the ISO set, include `network` in the POST body. Supply a free IPv4 `address` from the target network's static pool, `prefix` (1–30), `gateway` on the same subnet, and optionally `dns` (up to three IPv4 addresses) and `mac` (lowercase unicast). On /28 or larger subnets, the first nine host addresses are reserved. The job generates a MAC if omitted. It records the settings in `repair.network` for the final VM. This step does not reserve the address or attach a card.

Between `copying` and `ready`, `repairing` boots only the CD with no network card. `repair.inspection` shows the system and network cards. Repair requires Linux, a clean file system, the first disk as boot disk and one card. Windows is not supported. The CD sets the disk driver and network, disables cloud-init and reports `repair.agent`: `installed`, `firstBoot` (needs the guest's package sources) or `absent`. The worker shuts down the VM and checks that all repair settings and the CD are gone before `ready`. The copied system does not boot during repair.

The worker allows five minutes for the CD to start, 40 minutes each for inspection and repair, and five minutes for shutdown and cleanup. A timeout, invalid answer or uncertain result leads to `attention`. Retrying a failed repair takes a fresh copy.

`POST /api/v1/admin/migrations/{id}/cancel` takes `{"revision": 5}` with the current revision. `cancelling` waits for the task to end before removing the verified copy. `cancelled` releases the hold. Source files stay in place.
`POST /api/v1/admin/migrations/{id}/retry` takes the same body. Before `ready`, it removes the failed copy and starts again. After `ready`, it can only retry a refused pool move (see below). A disabled provider still allows cleanup, but must be enabled to start another copy. A stale revision or unavailable action returns 409.

`POST /api/v1/admin/migrations/go-live` accepts 1–32 ready copies. For example:

```json
{"migrations":[{"id":"copy-id","revision":12,"projectId":"project-id","name":"web","flavorId":"small","networkId":"private","start":true}]}
```

Use the original project, an active CPU flavor and a private network on the same provider. In `GET /api/v1/admin/cloud-resource/project/{projectId}` (`admin:cloud_resource:read`), choose an active `NETWORK` with a static IPv4 pool. Without repair, check `data.network.staticPool` for the default subnet. After repair, check `staticPool` on the entry in `data.network.subnetDetails` that matches the guest's address, prefix and gateway. A zone with DHCP has no static pool, even if the subnet has no DHCP range and `dhcp` is `false`. Older rows may lack `staticPool` until the next network sync. Go live checks the network and address availability again.

The first disk boots. The flavor sets CPU and memory, not disk size. The job reserves `address` for the new card and applies the project's default security group. It does not attach a public card. A file has no power state to check. Keep the original server off.

After repair, Go live uses the MAC, address, prefix and gateway in `repair.network`. It returns 409 if the address is taken or outside the network's static pool, or if the prefix or gateway does not match. The copy stays `ready`. Without repair, Go live allocates a free address. Configure it in the guest yourself.

Results in `data` follow request order. Each has `id`, `status` and either `migration` or `error`. A single refusal returns the HTTP error directly, including 409 for a stale revision or a conflicting action. `502` on Go live means that Proxmox did not answer: the copy stays `ready`. Go live and cancel cannot both win.

In `going-live`, the worker starts the VM at most once while it is still in staging. Set `start` to `false` to skip this step. A refused start returns to `ready`: retry with the same settings or cancel. If the start is unconfirmed and the VM is off, it stays in staging in `attention`. A delayed request could still start it. If the start completed and the guest has shut down, the worker hands it over stopped.

The worker records the server and disks before moving the VM. They count toward quota immediately. Server and disk charges start at confirmed handover, not when the rows were created. After an interrupted move, the worker or the first project action checks both pools and the VM UUID before confirming ownership. The worker never repeats the start. At `live`, use `serverId` to manage the server in the project.

If Proxmox does not answer during handover, the worker waits and checks again. The VM may be running. Keep the original off. The address and quota stay reserved, but there is no charge while waiting.

- If the pool move was refused (`attention` with `handoverRefused: true`), check the project's status, its provider attachment and the provider's pool permissions. Restore access, then POST the current `revision` to `/api/v1/admin/migrations/{id}/retry`. The worker returns to `going-live` and checks both pools and the VM again. It only finishes the handover. It never copies disks or starts the VM again. You cannot cancel at this point.
- A conflict in pool membership, VM identity or staged configuration puts the job in `attention` without Retry. Check the VM and both pools in Proxmox. Do not start a second copy or downgrade with the handover unresolved.

If Proxmox does not answer while the worker reads a task, the VM, a store or the network, the job keeps its state and asks again. `reason` says so until the next answer. A request that never reached the node is sent again. Cancel remains available in `checking`, `copying` and `repairing`. In `going-live` there is no Cancel: if Proxmox does not answer before the start request, or the request never reached the node, an operator's copy returns to `ready` with a `reason`, and nothing is started later. A customer's import repeats its checks and then sends the start again. A start that may have reached the node is never repeated. POST Go live again with the same settings, or cancel. An outage in the middle of a file upload to Proxmox ends a customer's import. The repair CD has five minutes to boot and 40 minutes for each command, also during an outage. A customer's import is cancelled 20 hours after its creation. When an import fails or is cancelled, its server shows `ERROR` at once, also while the cleanup still waits for the node. `reason` then keeps the cause, and the API logs `a migration waits for an answer from Proxmox`. The quota is released when the cleanup is done.

If the answer to a create, tag, copy or remove request is lost, the job has no task ID. It waits five minutes, then reads the node's active tasks, the VM and the target store. A request that never ran is sent again. A copied disk without a task result is recorded as `failed`, so that Cancel or Retry can remove it. If another VM has the number by now, the staged VM is not there: a create gets a new number, and a remove is done. If the outcome is not proven, for example because a volume is left that the VM does not use, or a create was cut off and left a VM outside the pool that the token cannot see, the job goes to `attention` and `reason` names what to check. Until it is settled, no other copy starts on that storage. Once the cause is gone, Cancel works, and for a copy the hourly check also settles it. For the other actions a missing task ID still blocks Cancel: check the task and VM in Proxmox.

In `attention`, read `reason`. A changed identity or disk stops removal. The API also logs `a migration needs attention` with the migration, node and task ID.
Every hour, cleanup reads again the copies in `attention` without a result. As soon as the task has ended, it records the result and frees the storage for other copies. A customer's import is then cancelled. An operator's copy stays in `attention` for Retry or Cancel. While a copy cannot be settled, the API logs `a disk copy without a result keeps other copies off its storage`.
After seven days in `attention`, cleanup cancels unfinished copies, but never around a task that may still run. A copy that reached `ready` never expires. Finish or cancel open migrations before deleting the project or downgrading.

### Project cost overview

`GET /api/v1/project/{id}/cost-info` returns the costs of the project and the
funds of the billing profile that pays for it. The MCP `get_project_cost` tool
passes through the same response.

**A field that is left out is unknown, not zero.** An amount that was read and is
zero is `0`; so is every amount of a project with no paying billing profile.

| Fields of `data` | Left out when |
|---|---|
| `balance`, `accountCredit`, `promotionalCredits`, `dueAmount` | the caller lacks `billing_profile:read` (in the organization that owns the profile, when that is not the project's), the organization lookup for the paying profile fails, or that amount cannot be read (`balance` needs the credits and the bills) |
| `billingProfileCostInfo` | as above, or the bills cannot be read |
| `currentMonthCosts`, `lastMonthCosts`, `forecastedMonthEndCosts`, `proratedMonthEndCosts`, `forecastApproximate`, `forecastApproximateReasons`, `forecastUnratedTypes`, and the breakdown `projects` | the caller lacks `billing_profile:read` in the project, the organization lookup fails, or the bills cannot be read |
| `payableAmount` | as for `balance`, or the profile or the tax rates cannot be read, or something is payable and there is no exchange rate from `currency` to `payableCurrency` |
| `payableCurrency` | as for `balance`, or the profile cannot be read; it is sent when only the exchange rate or the tax rates are missing |
| `currency` | the installation has no base currency, or it cannot be read; it needs no permission |

Two amounts say what is owed:

- `payableAmount` is what is left to pay **with tax** on issued (`SENT`) bills,
  in `payableCurrency`, the currency of the billing profile. It is the sum of the
  `unpaidGrossAmount` of those bills and what a card is charged for them. A bill
  paid past its total takes nothing off the others.
- `dueAmount` is the unpaid **net**, before tax, of issued and open bills. It is
  the figure that `balance` (credits minus due) uses.

`dueAmount` and every other amount except `payableAmount` are in `currency`, the
base currency.

### Project locations

`GET /api/v1/project/{id}/resource-types` lists the project's providers in attachment order, followed by enabled
Proxmox providers with no offerings, even if they have no rows. Each entry has its `serviceId`, `region` and the
`resourceTypes` it offers. A Proxmox provider lists only the region the project uses.

- `location` is the ID of the Proxmox provider, not a region name. Group entries by this ID. A missing `location`
  means the service applies everywhere or has no assigned location.
- On projects with several locations, linked providers share the location's `name`, `displayName`, `country` and `order`.
  Sort the choices by `order`, then display name and ID. Keep using the entry's own `serviceId` and `region` for
  `x-service-id` and `x-region-id` when creating a resource. `location` does not select a provider for writes.
- `counts` gives the number of project rows by type and `TOTAL` for that location. It repeats on each provider at the
  same location: do not add these counts together. A missing type has zero rows. An entry without a location has
  project-wide counts. A type with rows can still be listed after the provider stops offering new ones.
- `LOAD_BALANCER` is advertised once for the project's effective Proxmox region with compute and networking enabled
  and the load-balancer offer open, even if the region has no display metadata. Use this for new orders only. Read
  and manage an existing balancer by its verified project, service and resource row even if the offer has closed.
- `lbHttpRouting` on a Proxmox compute entry is for the load balancers whose `serviceId` is exactly this entry's:
  `"edit"` when [HTTP rules and cookie sessions](#http-rules-and-cookie-sessions-on-a-load-balancer) can be added and
  changed, `"clear"` when the operator has closed the offer and existing ones can only stay or be removed. It is absent
  when the site has not offered them and for a caller without `project:cloud_resource:manage`. It does not depend on
  `LOAD_BALANCER` in `resourceTypes`, which is for new balancers. A save checks the offer itself.

`GET /api/v1/init/{projectId}` always includes `access: {"grants": false, "workloadIdentity": false}` with the site's current switch values. Both values are false when no access configuration is present or it cannot be read. Operators edit `access` using `PUT /api/v1/admin/platform-configuration/{id}` (`admin:platform_config:update`), and read it from `GET /api/v1/admin/platform-configuration/current` (`admin:platform_config:read`). POST and PUT reject non-boolean switch values, quota limits (`projectProvisioningQuota.limit`, `organizationProvisioningQuota.limit`) that are not written as whole numbers from 0 to 9007199254740991 (`null` and `2.0` are refused too), and any other value of the wrong type with `400`, and store nothing then; `PUT .../{id}/regions` checks its list the same way. PUT retains each omitted switch independently. A fraction that an older version stored as a limit is answered as it is until it is corrected; a limit of 2.5 lets two be created.

`GET /api/v1/init/{projectId}` also returns `currentUserPermissions`: which of `project:cloud_resource:read`, `project:cloud_resource:manage` and `project:cloud_resource:api_access` the caller holds in the project, through a role or an access grant. [Project tokens](#project-tokens) cannot call this route. When they cannot be read, the request answers `503` instead of an empty list.

<a id="access-grant-routes"></a>**What an access grant opens.** Somebody whose only way into a project is an access grant finds it in `GET /api/v1/project` and calls its routes at the level of the grant: Viewer reads, Editor also changes, Full access also reads credentials. A missing right answers `403`. The project itself, its services, locations, public networks, price preview and event stream need Viewer. These answer `404`, as for a project that does not exist: billing, affiliate, members, invitations, settings, project tokens, service accounts, Vault, and personal sandbox API keys and registry tokens. A grant for a single server opens none of the project's routes. Nor does a grant count for personal sandbox API keys and registry tokens of a member of the project: making and using one takes rights held without a grant.

`GET /api/v1/init/{projectId}` includes `menu.hiddenServices` when the operator hides services across the site.
Keep these pages hidden even when they have rows. A service missing from `menu.items` for lack of an offering can
still have rows at the selected location. Keep its list and details available, without offering Create.
`menu.retainedRegistryTokens` is true for callers with `project:cloud_resource:api_access` when the project has
customer tokens without an enabled registry. Unless the registry is hidden, keep token listing and revocation
available in every location, even before the first image push or after the last registry is detached.

`POST /api/v1/project/{id}/resource?type=SERVER&location={locationId}` filters before paging. Keep the location on each
page. Only rows known to belong to a different location are left out. Rows without a provider and rows of disabled,
detached or unassigned providers appear in every location. `location=` with no ID, or an ID outside the project,
returns `400`. An attached location with no rows returns an empty list. Without `location` the list still covers the
whole project. SSH keys, certificates and search stay global. Cloud hits in `GET /api/v1/search/{projectId}` include
`data.serviceId`. Match it to the provider's `location` before opening the list or detail page.

`GET /api/v1/project/{id}/resources/counts?location={locationId}` returns the same counts as the location entry, including
all security groups in the list. Without `location` it still discounts the default group of each provider. When there
are no entries in `resource-types`, use `GET /api/v1/project/{id}/resources/counts?includeDefaultGroups=true` for the
project-wide list sizes. Cached lists and details need no provider headers.

An object store entry also carries, for a caller who may read the project's API access:

- `s3Endpoint`: the address S3 clients use.
- `s3Region`: the region they sign with. It can differ from the location's `region`: a store installed by Managed
  services is signed with `us-east-1` and sits under the site's own region key.

Both are left out when the provider lists several regions and this location is not the signing one.

### Network peerings

Use `/api/v1/project/{id}/network-peerings` at locations that advertise `networkPeering` in `/init`.
`GET` requires `project:cloud_resource:read`; changes require `project:cloud_resource:manage`.
Project tokens need `read` and `manage` respectively. Use network **row IDs**, not provider names.

**Before connecting:** each network can reach the other's agreed ranges by private address. Security groups still
apply. At the same location the unchanged default group admits the peer **at once**, and the unchanged Kubernetes
worker group exposes NodePorts **30000–32767 at once**. At another location add rules for the peer ranges.
Two networks of one project at one location already reach each other, except a network with its
[own gateway server](#networks-with-your-own-gateway-server). Such a network cannot be connected.

- `POST` with `{"networkId":"net-a","peerProjectId":"other","peerNetworkId":"net-b"}` asks to connect.
  Each ID is 1–64 letters, digits, `_` or `-` (ASCII). The other project sees your project and organization names,
  network and ranges. A new request returns `202 waiting` for seven days. Only the two supplied IDs appear in
  `data.peer`; the response does not confirm the target exists. The API accepts immediately (`200`) within one
  project or when a signed-in browser user can manage both projects. Across projects, personal and project tokens
  always require a separate acceptance. An existing pair returns `200` without accepting an incoming request, also while another network change is being applied.
  A closing pair or a limit of 10 live connections or 20 outstanding requests per network returns `409`.
  Both immediate acceptance and `POST /{peeringId}/accept` return `409` if an existing datacenter firewall rule
  connects the networks or references a missing firewall group, or if a rule that might connect the pair uses an
  address that cannot be resolved. Ask the operator to check the datacenter firewall. A failed firewall read returns
  `503`; retry after a moment. Diagnostic details are in the API log, not the response.
- `GET` returns `data.items` and `data.canManage`, which reports whether the caller has the project's cloud resource
  manage permission. Filter with `?networkId=net-b`. Each item includes `id`, `status`, `direction`
  (`incoming` or `outgoing`), `local`, `peer`, `createdAt`, and, where applicable, `sameLocation` and `expiresAt`.
  The oldest 20 incoming requests show your current ranges and the requester's original ranges. After acceptance
  both sides see the network names, IDs, service IDs and agreed `cidrs`.
- `POST /{peeringId}/accept` as the receiver with `localNetworkId`, `localCidrs`, `peerNetworkId`, `peerCidrs`
  copied from the two displayed networks. All four fields are required. A change or expiry returns `409`.
  Review the networks again; if the requester changed ranges or the request expired, they must ask again.
  Success returns `200`. Poll the list: `connecting` means the rules are not confirmed yet, `connected` means
  they are in place, `unconfirmed` means the location cannot confirm them, and `tunnel_down` means the locations
  cannot reach each other.
- `POST /{peeringId}/reject` as the receiver deletes a waiting request (`204`).
- `DELETE /{peeringId}` from either side cancels a request (`204`) or starts closing a connection (`202 removing`).
  New connections stop once the rules are withdrawn. **There is no guaranteed cutoff time for open connections.**
  Wait for the row to disappear before asking again. A suspended project cannot ask or accept, but can still end
  a connection. Existing rows can still be listed and ended after the operator switches peering off.

### Managed Vault Transit keys

Use an interactive customer session and pass `?serviceId={vaultServiceId}&location={locationId}`
on every request under `/api/v1/project/{id}/vault/keys`. `GET` requires `vault:read`
and returns each key's `name`, `latestVersion` and `minDecryptionVersion`.
The following changes require `vault:admin` and an `application/json` body.

| POST suffix | Body example | Result |
|---|---|---|
| none | `{"name":"orders"}` | Metadata of the new key. A name has at most 64 letters, digits, `_`, `-` and `.`, and starts and ends with a letter, a digit or `_`. |
| `/{key}/config` | `{"expectedVersion":3,"minDecryptionVersion":2}` | Updated key metadata. Choose a minimum from 1 to the current latest version. Older ciphertext cannot be decrypted unless the minimum is lowered again. No key material is trimmed. |
| `/{key}/delete` | `{"expectedVersion":3,"confirm":"orders"}` | For key `orders`, returns `data: {"name":"orders","deleted":true}` only after verified removal. The confirmation must match the key name exactly. This removes **all versions** and makes their ciphertext unreadable. |

Use the latest version you reviewed as `expectedVersion`. A stale version returns `409`.
So does `POST .../keys/{key}/rotate` within an hour of the last rotation, with a message that says so.
Refresh metadata after a conflict or an unconfirmed change; do not retry automatically.
An unresolved deletion still occupies a slot. Encrypting never creates a missing key.

### GitHub runner pool drain

`POST /api/v1/project/{id}/runner-pools/{pool}/drain` stops new VM reservations.
If the pool owns a GitHub scale set, it stays `DRAINING` until the last VM is gone
and the listener has read through queued job events. Read the pool to wait for
`PAUSED`. Pool reads include `drainReason` after an automatic drain (`github_scale_set_removed`: somebody
deleted the scale set at GitHub, and a resume makes a new one) and
`bootFailures` when one or more consecutive boots timed out. They also include `vms`, the live
VMs by state, and `capacityReason` (`max`, `node`, `storage`, `address` or `site`) when an active pool cannot
reach its limit. `address` means the subnet has too few free static addresses. New slots can start as addresses become free.
Job reads include `repository`, `result`, `waitSeconds` and `io` when they are known. No field
changes the routes or their permissions. See [GitHub runner pools](github-runners.md).

### GitHub runner pool sizing

`PUT /api/v1/project/{id}/runner-pools/{pool}` takes the same body as the create and changes `flavorId`, `max`, `minIdle`
and `longestMinutes` of a `PAUSED` pool with no pending `operation`. The pool keeps its GitHub scale set. The project quota
changes by the difference. A running or pending pool answers `409`. `longestMinutes` is 1 to 1440 (24 hours) in every new
request; a larger value answers `400`.

### GitHub runner pool on a project network

The body of a runner pool takes an optional `networkId`, a network of the same project and provider.
Without it the pool uses the isolated runner network of the site. Pool reads return `networkId` and
`networkMode` (`project-static` or `project-dhcp`). A network of another project or provider answers `400`; a network or an
address mode that the location does not offer for runners answers `409`. `GET /api/v1/project/{id}/github?purpose=runners`
lists the offered modes per provider in `networkModes`. A `PUT` without `networkId` moves the pool to the isolated network. While a pool names a
network, deleting the network or one of its subnets answers `409`.
See [pools on a project network](github-runners.md#pools-on-a-project-network).

### Physical servers

Projects that the operator approved can rent physical servers where the location [offers them](metal-delivery.md#self-service-for-customers).
Paths are below `/api/v1/project/{id}`. Reads need `project:cloud_resource:read`, all others `project:cloud_resource:manage`.
A [project token](#project-tokens) of level `read` or `manage` works too.

| Route | Request and result |
|---|---|
| `GET /baremetal/offers` | `classes` with size, `gpuModel` and `gpuCount` where a server has GPUs, `monthlyPrice` and `available`, `images` (`gpu`: approved for classes with GPUs), the project's `networks` that a server can join, `limit` and `used`. `403`: the project is not approved. `404`: nothing can be ordered here |
| `POST /baremetal` | `name` (host name), `class`, `image`, `networkId`, and `keyName` or `sshPublicKey`. Needs the header `Idempotency-Key`. `202` with the server. The image `iso` takes no key and no class with GPUs |
| `GET /baremetal` | The rented servers, newest first |
| `GET /baremetal/{server}` | One server, also after its return |
| `GET /baremetal/{server}/iso` | For the image `iso`: `finishUrl`, `ip`, `gateway`, `cidr`, `dns` and `mtu` for the answer file, the `serviceId` of the ISO library, and the `deadline` while the portal waits for the ISO or the installer. Needs `manage`; a read-only personal token gets `401`, because `finishUrl` works without a login |
| `POST /baremetal/{server}/iso` | `mediaId`, or `url` with `sha256`. Starts the installation. `202` with the server, after the download of a `url` |
| `POST /baremetal/{server}/installed` | The installer is done, when it cannot call `finishUrl` itself. `202` with the server |
| `POST /baremetal/{server}/power` | `action`: `on`, `off` or `reboot`. `202` with `operation`. A repeat is the same request |
| `DELETE /baremetal/{server}?name=<name>` | Returns the server, or cancels its installation. `202`, also to a repeat |

`state` is `installing` (with `step`), `delivered`, `network_down`, `suspended`, `failed`, `returning` or `returned`. `fault` says what is wrong and what to do.
`power` is the last state that the server's management controller reported, and absent when it is not known.

- **Order.** The server gets the lowest free address of the network's first subnet. Machine, address and installation are taken
  together: a refused order leaves nothing. `409` says why: none of the class in stock, the project's limit, no price for the
  class, no free address, the GPU quota, or a busy location (with `Retry-After`). While work at the location is on hold, an
  order is `409`, too, and so can be a power request. A return is always taken.
- **GPUs.** They count in the project's [GPU quota](gpu-quota-claims.md) from the order until the returned server is erased.
- **Own ISO.** Projects that the operator allows also see the image `iso`: an [unattended installation from their own ISO](metal-iso.md),
  without a console. The order waits at most 24 hours (`step` `waiting_for_iso`) for it.
  A class with GPUs cannot be ordered with it (`400`), nor with any other image without `gpu`.
- **Retry.** A repeat with the same key and body answers the first order and `Idempotency-Replayed: true`, also after its return.
  Another body under that key is `422`. The key belongs to the caller and the project and does not expire.
- **Charge.** From `deliveredAt` to `returnedAt`. Power does not change it. A failed installation is not charged, and neither is
  the time in which a delivered server is `failed`.
- **Network down.** The connection of a delivered server is down or cannot be checked, for example after a restart at the
  location. The server and its disks stay as they are, the charge goes on, and it is connected again without your help.
- **Return.** It erases every disk and cannot be undone. It also works for a suspended project.
- **Suspended project.** The server loses its network and is asked to shut down. Only `off` and the return are allowed. When the
  project is active again, the server starts again, unless you had switched it off.

A project cannot be deleted while it rents a server.

### Bucket objects

`POST /api/v1/project/{id}/cloud/{resourceId}/action` with `DELETE_OBJECT` deletes exactly the object in
`data.objectName`. A name that ends in `/` is a folder: everything under it is deleted, and an object of the same name
without the `/` stays. `LIST_OBJECTS` returns folder names with the `/`. From v0.20.0 an empty list means that the bucket or
the folder is empty: when the store cannot be read, `LIST_OBJECTS` and `LIST_APIS` answer an error, `409` with "Rotate the
project's S3 key" when it refuses the stored key of the project, and `503` when the location has no connection yet. `DELETE_OBJECT`, `UPDATE_OBJECT` and `DOWNLOAD`
without an `objectName`, `CREATE_FOLDER` without a `folderName`, and an upload without the `objectName` parameter answer
`400`. An upload over the bucket's quota answers `409`, and `503` when the store is busy, as RustFS is for the first
uploads after a quota was set: nothing was stored, send it again.

`DELETE_OBJECT`, `UPDATE_OBJECT`, `UPDATE_BUCKET_METADATA`, `CREATE_FOLDER`, `DOWNLOAD` and an upload are each one event
`CLOUD_RESOURCE_ACTION` in the audit log when they succeed, with the action and the bucket. A folder that is deleted is one
event, whatever it holds.

An upload (`POST .../upload-bucket-file`) has no limit for its whole duration. When its sender sends nothing for two
minutes it answers `408` and nothing is stored.

### Bucket usage

A `BUCKET` create on a provider that is `DISABLED` answers [`503`](#a-provider-that-is-disabled); what is there can be read and deleted.
A `BUCKET` create on a RustFS store answers `400` for a name that the S3 gateway reserves, such as `assets` or `admin`.
If the store changes during creation, the portal also returns `409` and does not record the bucket on the new store.
Check the bucket list before trying again.

The `data` of a `BUCKET` resource holds the last usage that was read (`sizeInBytes`, `sizeInGb`, `objectCount`, and
`quotaBytes` with a quota) and, once one of them changed, `pastUsage`: up to 96 entries, oldest first and at most one a
minute, each with the numbers before a change and `until`, the time the portal saw it. The charge uses it for minutes or
hours it has not billed yet. For RustFS, `usageCountedAt` is the last `certified_at` the store reported for this bucket,
in seconds since 1970 by the store's clock. The field is absent until the portal sees a count. Neither bucket creation nor
a sync sets an estimated time. See [sizes after a restart](cloud-integration.md#sizes-after-a-restart-of-a-rustfs-store).

### Object names and bucket settings

An object name has 1 to 1024 bytes of UTF-8, no line break or other control character, and no `.` or `..` between slashes.
Spaces, plus signs and letters of any script are fine. From v0.20.0 another name answers `400` with the reason, for the upload and for the
actions `DOWNLOAD`, `CREATE_FOLDER` and `UPDATE_OBJECT`; before, most answered `500`. `DELETE_OBJECT` refuses only an empty name, so
an object that an S3 client stored under another name can still be deleted.

What the object store itself refuses keeps its meaning from v0.20.0: `404` for an object that does not exist, also from a download link,
`409` when the limit of the bucket or the project is reached, and `400`, `403`, `404` or `409` with the store's code and text for the rest.

| Action | Data | `400` |
|---|---|---|
| `SET_QUOTA` | `{enabled, maxSizeBytes, maxObjects}` | With `enabled: true` neither limit is above 0, or one is below -1. `0` or `-1` next to a real limit means that this one has no limit. To remove the quota, send `enabled: false`. RustFS has no `maxObjects`. |
| `SET_OBJECT_LOCK` | `{mode: "GOVERNANCE", days}` | `days` is below 1, or the mode is another one. `COMPLIANCE` is not offered: nobody could delete the objects, or the project, before the retention ends. `GOVERNANCE` keeps an object from being deleted by mistake until its retention ends, but not beyond the end of the project: [deleting the project](managed-object-storage.md#locked-objects-at-the-end-of-a-project) deletes locked objects too. |
| `SET_LIFECYCLE` | `{rules: [{id, prefix, enabled, expirationDays, noncurrentVersionExpirationDays, abortIncompleteMultipartUploadDays}]}` | A rule has no `id` or a negative day count. A new or changed rule needs at least one positive day count. To change a rule with additional S3 filters or actions, use an S3 client. |
| `SET_CORS` | `{rules: [{allowedMethods, allowedOrigins, allowedHeaders, exposeHeaders, maxAgeSeconds}]}` | A rule has no method or no origin, a method other than `GET`, `HEAD`, `PUT`, `POST` and `DELETE` (in capitals), or a `maxAgeSeconds` below 0. An empty list removes the rules. |

`SET_LIFECYCLE` replaces the entire list. Copy each rule you want to keep from `GET_SETTINGS` (`result.lifecycle`)
without changing its fields. The portal keeps the original rule XML, including tag and size filters, transitions,
Ceph archive-zone filters and RustFS delete marker and version cleanup. An empty `prefix` does not imply that the
rule applies to all objects. Omitted rules are removed; an empty list removes all rules. If the portal cannot read
the configuration, it does not write a replacement. If a rule you want to keep contains an unrecognized filter,
the save returns `400` rather than risk applying the rule to more objects. Check the filter with an S3 client.

When the store does not answer for one part of the settings, `GET_SETTINGS` names it in `result.unread` (`versioning`, `quota`,
`cors`, `tags`, `grants`, `policyJson`, `website`; absent when every part was read). The value of such a part is not what the
bucket has: read again before you write it, because a save replaces the whole part.

### Who can use a bucket without a key

`POST /project/{id}/cloud/{resourceId}/action` with `IS_BUCKET_PUBLIC`, `MAKE_BUCKET_PUBLIC` or `MAKE_BUCKET_PRIVATE` answers
`{result, access}`, read from the store: the whole bucket policy, whoever wrote it, and on Ceph also the bucket ACL.
`GET_SETTINGS` has the same `access` in its result, and leaves it out when the store did not say.

| Field | Meaning |
|---|---|
| `result` | `false` only when the bucket is proven private. `true` for `public` and for `custom`. |
| `access.state` | `private`, `public`, or `custom`: the policy cannot be judged for sure (conditions, `NotPrincipal`, `NotAction`, `NotResource`, patterns in a principal, actions other than read, list and write), so the bucket may be public. |
| `access.read`, `access.list`, `access.write` | `no`, `maybe` or `yes`. |
| `access.statements` | The `Sid` of each statement that gives, or may give, something without a key (`statement 2 (no Sid)` for one without). |

`MAKE_BUCKET_PRIVATE` removes what `access.statements` lists, also a customer's own statements, and switches a website off. Grants
to keys, other statements and every `Deny` stay. It reads the policy back: `409` names the statements that are still there.
`MAKE_BUCKET_PUBLIC` adds one statement that lets everybody read the objects and changes no other. When the store does not say who
has access, the three actions answer `503`; before v0.20.0 `IS_BUCKET_PUBLIC` answered `false` then.

### Billing profile summary

`GET /api/v1/project/{id}/billing` (MCP `get_project_billing`), the billing profile reads
(`GET /api/v1/billing-profile` and `/billing-profile/{billingProfileId}`) and the operator's
`GET /api/v1/admin/billing-profile/{id}` answer the profile with four figures: `balance`,
`accountCredit`, `promotionalCredit` and `currentMonthUsage`. Each is left out when it could not
be read (`balance` needs the credits and the bills). A missing figure is unknown, not zero; an
amount that was read and is zero is `0`.

From v0.20.0 the operator's list, `GET /api/v1/admin/billing-profile`, does the same with its figures: `balance`, `accountCredit`,
`promotionalCredit`, `currentMonth`, `lastMonth` and `forecastedMonthEnd`. Before, one that could not be read was `0`.

Where another organization owns the profile that pays for the project, `GET /project/{id}/billing` answers the full profile
only to a caller with `billing_profile:read` in that organization. Everybody else on the project gets `id`, `status` and
`currency`: enough to tell whether the profile is suspended. `unpaidBills` of `GET /project/{id}/resource/count` is `0` there
for a caller without `billing_profile:read_invoices` in that organization. Before v0.20.0 both answered every member of the project.

With billing configured, `POST /api/v1/project/{id}/billing/{billingProfileId}` and `PUT /api/v1/project/{id}/organization`
return `409` if a project with billable resources would move to a `NEW` profile or an organization without a billing profile.
This includes sandboxes, builds, sandbox snapshots and functions. While a create or a suspension works on the project, or when
the billing profile of the target organization changes during the move, the move can also return `409`; try it again later. [Billing](billing.md#10-suspension-lifecycle-dunning) describes the move rules.

### Card and deposit confirmations

`GET /api/v1/callbacks/payment/{gateway}/card/confirm/{transactionId}` requires permission to manage payment methods
on the transaction's billing profile. `GET /api/v1/callbacks/payment/{gateway}/funds/confirm/{transactionId}` requires
permission to add funds. The stored transaction determines the gateway. From v0.20.0, a `200` returns, for example,
`{"data":{"status":"PENDING","message":"Payment is pending. Check your billing history before paying again."}}`
instead of `{}`. Only `SUCCESS` confirms a saved card or a received payment. `PENDING` and `PROCESSING` are not final;
`FAILED` and `CANCELLED` are not successes. Read the bill or savings contract separately to check its state.

### Savings commitments

`POST /api/v1/savings-contracts/{billingProfileId}` and `POST /api/v1/admin/savings-contracts/{billingProfileId}`
require a positive `monthlyCommittedAmount`. The schedule matching `durationMonths` sets the inclusive monthly limit
`maxAmount` for both upfront and monthly contracts. An amount above that limit returns `400`. An omitted limit leaves
the term uncapped. Existing contracts keep their terms.

### Creating a resource once: `Idempotency-Key`

`POST /api/v1/project/{id}/cloud` (every resource type) takes an optional request header `Idempotency-Key`: 1 to
255 printable ASCII characters without spaces, chosen by the client, one per thing it wants created (a UUID). A
create is not safe to repeat blindly: a client whose connection dropped while a server was being built does not
know whether the server exists. With the header:

| The key was… | Answer |
|---|---|
| never seen in this project from this caller | the create runs |
| used by a request that still runs | `409`, `Retry-After: 10`; nothing is created |
| used by a create that succeeded, same body and provider | the status of the first answer and the resource it created **as it is now**, with the response header `Idempotency-Replayed: true`; nothing is created |
| used with a different body or provider | `422` |
| refused before any effect was possible | the same key can be used again, including after a `409` at admission for a full VLAN range or fewer than 24 free addresses for a Kubernetes cluster |
| dispatched but the result is uncertain, including a success without a row ID | `409` without `Retry-After`; look up the key and reconcile instead of sending another create |
| used by a create whose resource was deleted since | `409` |

A key is the caller's: it is kept per project and per signed-in user (the token's issuer and subject), so another
member of the project who sends the same key and body gets a create of their own, never the first member's resource
(a keypair, which has no project, included). A completed key is kept for 24 hours. An unfinished request
becomes uncertain after 30 minutes, not available for reuse. What is stored is
a hash of the key, an HMAC-SHA256 of the body under a key derived from the platform's encryption key
(`proxcloud.encryption.default.key`, so a server's `adminPass` in the body cannot be tested against what is stored),
the requested provider (`x-service-id`, else `?serviceId=`, else empty), the attempt ID, status and available resource identifiers, never the
body or the answer. Older records without a provider field still compare only the body. A replay answers the
resource's row: a secret that a create shows once (a generated private key) is not shown again. Without the header
a create behaves as before. A create body is at most 1 MiB (`413`).

**Recover a create.** `GET /api/v1/project/{id}/cloud/creates/{key}` requires project cloud read access. Use the same
issuer and subject as the create, including when switching to a read token. Percent-encode the key as one URL
segment. Use a random UUID, never a secret: intermediaries may log URLs. The response is `200`, `Cache-Control: no-store`,
with `data.state` and, when known, `resourceId`, `serviceId`, `type` and the original `externalId` inside `data`.
This read does not call the provider, return row contents or expose account keypairs.

**Proxmox volumes.** A `VOLUME` create answers `200` with the volume's `id`, also while other servers of the project are
being created, renamed or deleted. A `502` that says the volume was created means that its disk exists and could not be
recorded yet: do not create it again. It appears in the list of volumes with the next sync, under a name made from its
server or disk. The lookup above then answers `UNCERTAIN`, with the disk's `externalId` when it is known. A server that is locked by
another operation gets no new volume (`409`): nothing was made, and the key is free again.

Volume changes, server deletes and resizes of one project run one after another, in the order they came. One that
waited a minute answers `409` "Other changes of this project's servers and volumes are still running. Try again in a
minute" with `Retry-After: 60`. It changed nothing, and the key of a create is free again.

**Proxmox SSH keys.** `POST /api/v1/project/{id}/cloud` with `type: KEYPAIR` creates an account key.
A new create with a name already used by the account returns `409`, even when the original key lives at another
location. It does not replace the stored public key. To introduce a replacement, create it under a new name.

| `state` | Client action |
|---|---|
| `IN_PROGRESS` | Poll after `Retry-After` seconds. |
| `DONE` | Read `resourceId` in the same project. A queued server or image still needs to finish building. |
| `UNCERTAIN` | Keep the key and identifiers, stop automation and reconcile. A returned external ID is a clue, not permission to adopt. A missing or foreign row, a rowless success or `CREATE_UNCONFIRMED` is not proof of absence. |
| `FREE` | No retained record for this caller and project. Only within the original 24-hour window, on a fully upgraded site and with the same principal, can a client retry the same bytes, key and service. Never retry with a fresh key on that basis. |

An unfinished or explicitly uncertain record has no automatic expiry. Validation before dispatch and a known
first-write firewall lock refusal release the key. So does a Proxmox volume whose server or storage stayed locked by
other operations (`409`): nothing was made. So does a sandbox that the cluster refused to create, for example
over its quota, unless the create had to write the project's image pull credential first. So does every refusal of a database or Kubernetes cluster create
before its first write, for example a restore while the backup store does not answer, or a cluster that no machine has
room for: repeat the request with the same key. A provider's `Retry-After` alone does not release it. Provider
failures without positive refusal evidence can therefore require operator review. Wait for every API replica to
reach level 7 or later and for all job workers to upgrade before relying on recovery. The header identifies only
the responding replica, not the writer of an earlier key. A failed lookup or a `404` is not `FREE`.

The customer console sends a key with every create of a server, a database (a restore included) and a Kubernetes
cluster: one per submission, reused while the form is unchanged and replaced when the form changes or a create
succeeds. While the first try still runs it goes to the list and says that the resource is still being created. When
the result of a database or cluster create is uncertain, the form stays open and says to look for it in the list first.
Closing that form and opening it again starts a new submission with a new key. The other creates (volume, network, bucket,
file share, snapshot, image, security group, DNS zone, load balancer, sandbox) send a key, too. The same values
keep their key after a lost answer or any refusal, also in a form that was closed, until a create succeeds, the API says that the
created resource no longer exists, or the page is loaded again.

### Create a private image from a server (Proxmox)

`POST /api/v1/project/{id}/cloud` with `{"type":"IMAGE","data":{"name":"golden","serverId":"101"}}` checks the
server and reserves disk quota, then answers `202 Accepted` with the private image row. Use an `Idempotency-Key` to
recover the same row if the connection drops. An import with `data.url` still returns the completed image (`200`).

Poll `GET /api/v1/project/{id}/cloud/{resourceId}` using the returned `id`. While `data.image.status` is `pending`,
`data.jobId` identifies the build and `externalId` is not a template ID. Use `externalId` as `imageId` only when
`data.image.status` is `active`. A failed request after admission shows `error` and `data.image.fault.message`;
the failed row can be deleted. A build whose ownership cannot be verified stays pending for operator review.

The image is a copy of the server's disk, with its accounts, passwords, SSH keys and machine ID. The login the source
was created with is not part of the image's settings: a server created from it gets only the `keyName`, `adminPass`
and user data of its own request, besides what is on the disk.

### Proxmox flavor and public image catalogs

`POST /api/v1/project/{id}/cloud/action` reads the selected provider's catalog. Send `LIST_FLAVORS`,
`PUBLIC_IMAGES`, or `PUBLIC_IMAGES_AS_CLOUD_RESOURCE` in `action`. A successful read with no matching entries
returns `200` with `data.result: []`, as does a missing or non-Proxmox provider. A read error for the selected
provider record, flavor catalog, or live image inventory returns `503` with a retry message and no result.

`LIST_FLAVORS` includes `data.networkMbps` on each limited flavor in `data.result`. This is the maximum in
whole Mbps **per network card, in each direction**. Server lists and details show `data.server.networkMbps`
only when all managed cards report the same positive whole Mbps limit in force. The last observation may
remain during a read failure. Pending Proxmox changes are not shown. Sending `networkMbps` in a customer
create or resize does not set a limit.

#### Setting a flavor's network speed

`GET /api/v1/admin/flavors` (`admin:service:read`) includes the stored `networkMbps`, including an explicit 0.
`GET /api/v1/admin/flavor-categories/flavors` (`admin:flavor_category:manage`) shows only positive limits.
With `admin:service:manage`, send the flavor to `POST /api/v1/admin/flavors` or `PUT /api/v1/admin/flavors/{slug}`.
For example, a complete `PUT` body for a 1 Gbps flavor:

```json
{"vcpus":2,"ramMb":4096,"diskGb":40,"active":true,"networkMbps":1000}
```

`networkMbps` accepts integers from 0 through 100000; other numbers return `400`. Omission or `null` keeps
the previous setting. A never-set flavor leaves manual Proxmox rates alone. Use 0 to remove a managed limit.
`DELETE /api/v1/admin/flavors/{slug}` requires the same manage permission and returns `202`. Existing VMs keep
the last setting for that tag. A later `PUT` of a deleted flavor that had a speed returns `404` and changes nothing.
`POST` adds it again; without a speed it starts at 0. `POST` with the slug of a flavor in the catalog returns `409`
and changes nothing: use `PUT` to change a flavor.

Servers that already have the flavor follow a new speed with the provider sync
([when, and what delays it](cloud-integration.md#existing-servers-follow-their-flavor)). In the list, each flavor
with a `networkMbps` has `networkServers`:

```json
{"slug":"small","networkMbps":100,"networkServers":{"total":40,"pending":3,"own":2}}
```

`total` counts the servers of the flavor, without those still being created. `own` counts those with an override,
including explicit no limit. `pending` counts those whose cards have not all been read at their wanted speed, using
an override when present. The observations in server rows are about a minute old. If the count fails, the list comes
without `networkServers`.

#### Setting one server's network speed

- `GET /api/v1/admin/cloud-resource/{id}/network-speed` requires `admin:cloud_resource:read`. It reads the
  resource row and policy without contacting Proxmox.
- `PUT /api/v1/admin/cloud-resource/{id}/network-speed` requires `admin:cloud_resource:manage`. Send `{"mbps":200}`
  for a limit, `{"mbps":0}` for no limit, or `{"mbps":null}` to follow the flavor again. The key is required and
  numbers must be whole Mbps from 0 through 100000. Invalid bodies return `400`.

Both return the policy and last verified observation in `data`, for example:

```json
{"data":{"mode":"own","mbps":200,"flavorMbps":100,"appliedMbps":200,"applied":true,"by":"operator-subject","at":"2027-01-02T10:00:00Z"}}
```

`mode` is `flavor`, `own`, or `unlimited`. `mbps` is absent when following a never-set flavor; `flavorMbps` is absent
when the flavor has no managed speed. `appliedMbps` is absent when there are no cards, their rates differ or have not
been read, or no speed is managed. `applied` indicates whether the wanted speed is in force or no change is needed.
`by` and `at` are present only for an override.

Setting an override can return `200` with `applied: false` when Proxmox cannot apply it immediately; the provider sync
retries. Returning to the flavor removes the override only after Proxmox confirms the change. Following a never-set
flavor without an override leaves manual rates alone. A missing or non-Proxmox server returns `404`; a build, rebuild,
other operation, unreadable or replaced VM, worker, or load balancer machine returns `409` on `PUT`. Saving a new or
changed override also returns `409` while the project is being deleted. Use the flavor for workers and load balancer
machines. A successful change is audited as `UPDATE_NETWORK_SPEED` on the cloud resource, with the before and after
mode and speed. An unchanged repeat does not emit an event. Customer responses never expose the policy or its operator
metadata.

### Project apps (Proxmox)

Wait for [API level](#api-level) 13 or higher on every replica before using apps. The level does not mean
that a location offers an app. Paths below start at `/api/v1/project/{id}`. Apps are off by default. `GET /apps` requires
`project:cloud_resource:read`. It returns `data.apps` (enabled manifests without scripts, each with
`locations: [{serviceId, ready, why}]` and `cloudNameField`) and `data.cloudEnding`. An empty list means
no app is offered. A nonempty ending and field let you request a name of this cloud.

Send the same `data` to `POST /apps/check` with `serviceId`, then to `POST /cloud?serviceId=…` with
`type: "APP"`. Both require `project:cloud_resource:manage` and, for apps with certificates,
`project:cloud_resource:api_access`. For example, the create body is:

```json
{
  "type": "APP",
  "data": {
    "app": "web-server", "version": "1.0.0", "name": "My site",
    "networkId": "net1", "publicNetworkId": "internet",
    "roles": {"server": {"flavorId": "small", "diskGiB": 12}},
    "values": {"hostname": "www.example.org"}
  }
}
```

`roles` overrides the smallest suitable active non-GPU flavor and minimum disk. A public role needs a
public network and a private network with platform-assigned addresses. Only a single private role can
use DHCP. `keyName` is optional and cannot be used with a project token. For `cloudName: true`, omit
the host name field. The portal chooses a name at creation and skips the DNS preview for that name.

Check returns `data.problems` (`field`, `message`) and `data.items` (DNS and certificate tasks) without
ordering anything. `data.roles` has the `flavorId`, `diskGiB`, `minDiskGiB` and `storage` that a create would use
for each role. Use them to price the order: an image can need a larger disk than the manifest. `storage` has the
`profile` and `class` of the disk as billing sees them. It is `null` while only the placement can decide them: the
site has no storage profile, or the profile has storages of several classes. Such a disk has no price in advance.
A role is missing while its image or flavor is not resolved. The limit
is 20 checks per project per minute. Public addresses are described by role.
A conflicting record is a task, not a refusal. To consent, send `data.replace` keyed by the item's `id`,
with its exact `replace` array as the value. Without consent the existing record stays in place.

Create accepts `Idempotency-Key` and returns `202` with the `APP` row. `400` includes validation problems
in `errors.details.problems`; `404` means the app is not offered. On a simple zone the portal places all
roles on one node. Create returns `409` if no node can host them together or the app version changed.
Create takes the public addresses of all roles at once, or none. If the public network has too few free addresses, or
the project's `floatingIps` quota has no room for all of them, it returns `409` with the network and how many are missing,
and nothing was created. Check reports the quota in `problems`; a create with other problems too returns `400` with all of
them. `409` also asks to try again when an address of the pool changed hands at that moment, and it refuses a public
network that was withdrawn, or lost its gateway, since the check. The addresses count towards the quota and are billed
from the create on. A role's `publicIp` stays empty until the address is on its server.
Check and create return `503` if the network zone cannot be read or the portal key is missing.
The app has no separate fee.

`GET /apps/{rid}` takes the row's `id` and requires read access. It returns `resource`, `todo`, `links`
(only after installation), `notes`, login labels and users in `logins`, `update` (a newer version or `""`),
`elsewhere` (DNS records managed outside the portal) and `onceNeeded` (one-time fields to supply again).
While the app is `RUNNING`, `todo` has its DNS records as the last check found them, at most ten minutes old while one is
not `READY`. Otherwise it has the tasks of the last run.
While the app is `RUNNING`, the DNS items of `todo` show the last check of each record, not the state at the end of the run.
`form`, `cloudNameField` and `cloudEnding` describe the settings of the installed version. `updateForm` is the form
of the version in `update`. An installed app keeps its settings and updates when it is no longer offered.
`needsApiAccess` says that `SET_VALUES` and `RETRY` need `project:cloud_resource:api_access` beside `manage`, and
`updateNeedsApiAccess` says the same of `UPDATE`. Both are true for apps with a certificate.
`POST /apps/{rid}/reveal` requires `project:cloud_resource:api_access`. Send `{"what":"logins"}` to get
`data.logins` with passwords or `{"what":"log"}` to get `data.log`. The response is `no-store` and the
audit event records the caller and the selection, not the contents. Form secrets are never returned.

**Mail apps.** Check and create refuse a gateway or webmail name that would redirect existing mail.
The DKIM preview shows `pxc…._domainkey.<domain>` because the install assigns the final selector.
For an installed app using direct delivery, `GET /apps/{rid}` adds two items to `todo`:

- `outbound-mail` waits for the operator's decision and the firewall write. It becomes `READY` when
  direct sending is open, or `ERROR` on refusal. The operator's note, if present, is plain text in `values`.
- `ptr` shows the gateway address and expected reverse name. It is `READY` only when that name is the
  sole PTR answer. The check caches results for one minute and never writes a reverse record.

Neither item delays installation or incoming mail. A relay needs neither item.

**Actions on the app.** Send `{"action":"SET_VALUES","data":{"values":{"hostname":"new.example.org"}}}`
to `POST /cloud/{rid}/action` using the app row ID. All three actions require the same rights as creation
and return `202` with the app row. Follow progress with `GET /apps/{rid}`. A suspended project, deletion
or another run returns `409`, except that you can replace a run `WAITING` for a certificate to correct a name.

- `RETRY` repeats the requested installation or repairs an installed app. Only one-time secrets are accepted in
  `data.values`. Supply the keys in `onceNeeded` again after a failed install. An installed app needs none.
- `SET_VALUES` takes `data.values` with the fields to change. Omitted secrets stay unchanged. Fixed fields
  cannot change. Pass generated keys in `data.regenerate` to rotate just those values. A password that only the first
  install uses, such as the WordPress administrator's, returns `400`: change it in the app. Pass `data.replace` as
  for creation to approve DNS replacements. Set `data.cloudName` to `true` and omit the host name to get a
  new cloud name, or to `false` and supply your own host name to leave it. Invalid settings return `400`.
- `UPDATE` takes `data.version` equal to the newer release version in `update`. Make a backup first.
  If the stored form no longer fits, `409` includes `errors.details.problems`. Send the corrections in
  `data.values` with the same update. Adding or removing a role requires a new installation (`409`).

After a failed server create, the app can stay `INSTALLING` while the portal checks whether the first
request left a VM. If no VM number came back, it can wait about 25 minutes from that attempt before ordering
a replacement. No second `RETRY` is needed.

A failed change keeps the requested settings and version for `RETRY`. After a failed `UPDATE`, `RETRY` and
`SET_VALUES` carry on with that update until it succeeds. The old links remain available, but the
app may still be using its old settings. Certificate renewals continue for unchanged names. If a host name
change fails, the portal withholds the new certificate. Retry the change or restore the previous settings
with `SET_VALUES`.

**Actions on an app's resources.** The server, its disks and its public address appear as ordinary
resources and are billed separately. The usual permissions and project status checks still apply.
Read actions (`GET_`, `LIST_`, `SHOW_`, `IS_`) are allowed. On the server you can also use:

- `REMOTECONTROL` and `SERIAL_CONSOLE` (not with a project token);
- `START`, `STOP`, `SHUTOFF`, `SHUTDOWN`, `REBOOT`, `SOFTREBOOT`, `REBOOT_SOFT`, `HARDREBOOT`, `REBOOT_HARD`;
- `ADD_SECURITY_GROUP`, `REMOVE_SECURITY_GROUP`, `CREATE_BACKUP` and `DELETE_BACKUP`.

On a disk you can also use `EXTEND`. Other changes return `409`, including `RESTORE_BACKUP`,
`SET_EGRESS_POLICY`, creating an image from the server and creating or attaching a disk on it.
`INVOKEACTION` follows the same rules as the action it wraps. Direct deletion also returns `409`,
even with `ifNoBackups=true` on the server. Change or delete the app instead.

`ADD_SECURITY_GROUP` on either server of a mail app returns `409` because the app manages its firewall.
The server of a [VPN app](#vpn-apps-preview) allows only the power actions of this list and read actions, except
`SHOW_CONSOLE_OUTPUT`. Its disks cannot be extended. A VPN is ordered without `keyName`.

`DELETE /cloud/{rid}` of an `APP` row requires `project:cloud_resource:manage` and also works in a suspended
project. It removes the DNS records the portal wrote for the app, its certificates' use, its servers with their
disks, backups and addresses, and its stored settings, then answers `202`. Your own records, security groups and
networks stay. It can be sent again after any error. `409` means that the app is still there:

- "The server is still being created": nothing was changed. Try again when the server is built.
- "This app is being changed": a step of the app is at work. Try again in a moment.
- "The DNS record could not be removed yet": the app is `DELETING` and keeps its servers and addresses, because
  the record may still point at them. Delete it again when the DNS answers.
- An unfinished server of the app is locked, or it is not known yet whether one is left: the app is `DELETING`.
  Delete it again later. If this does not end, an operator has to look at the server.

### A server create answers `202` (Proxmox)

`POST /api/v1/project/{id}/cloud` with `"type": "SERVER"` on a Proxmox provider checks the request, picks the node
and holds the project's quota, then answers **`202 Accepted`** with the server's row, before any VM exists. The
build (clone, configuration, disk, firewall, seed, start: about 40 s on the lab, up to 15 minutes for a full clone of
a large image) runs in a durable job (`pve.server.create/v1`, [durable-jobs.md](durable-jobs.md)). Every check the
create made before still answers at once: `400` for a request that cannot be built, `409` for the quota, the capacity
or a spread group, `503` for a cluster that cannot be read.

The row answered with keeps its `id`. Until the server exists:

- `data.server.status` is `BUILD` and `externalId` is `pc-build-<unix>-<nonce>`, not a vmid; `data.jobId` names the
  job. The row is not billed and does not count in the quota twice (the create's reservation holds it).
  While pending, `info.createdAt` records the request and `createdAt` is absent. Once the worker
  reads back the finished VM, `createdAt` records its creation time for billing and history.
- Actions and a delete answer `409` "The server is still being created. Try again in a moment", with
  `Retry-After: 10`, as for a VM still being built. So does a volume create, an image or a volume attach that names
  the row's `id` as its `serverId`.
- Once built, the row takes the server's data: `externalId` is the vmid, `data.server.status` its state (`ACTIVE`;
  `SHUTOFF` for one that did not start: start it from its page). A server whose project was suspended or started its
  deletion while a stopped process's job resumed it is taken as it is and left stopped.
- A build that fails sets `data.server.status` to `ERROR` and `data.server.fault.message` to the reason.
  If `data.createUncertain` is true, keep the key and ask the operator to reconcile, even if the fault text suggests retrying.
  A refusal the build itself meets arrives this way, not as the create's status: a privilege the provider's token lacks (the
  seed's `Datastore.AllocateTemplate`), an image deleted while the create waited ("Image … is no longer available").
  `data.createFailure` is the reason as a code, such as `image_gone` or `project_refused`. Beside `createUncertain`,
  `data.createBuild` (`name`, `vmid`, `uuid`, `started`) names the unfinished VM an operator has to look for.
  Such a row may only be deleted (`DELETE` removes the row; there is no VM); an action on it answers `409` "The create
  of this server failed. Delete it and create it again". It is kept for 24 hours. One reason leaves a server that may
  be this create's, for example when its host stayed down for an hour: "The platform cannot tell whether this server was
  made. Look for a server of this name in the list before you create it again."
- The create's audit event (`CLOUD_RESOURCE_CREATE`) is written when the job ends, in the name of who asked:
  `SUCCESS` under the vmid, or `FAILURE` with the reason the row shows. A refusal of the request itself is audited at
  once, as for any create.

Read the row (`GET /api/v1/project/{id}/cloud/{resourceId}`) until its status is no longer `BUILD`; the console's
Servers page and server page refresh every 5 s while a server builds. A restart of the API during the build does not
lose it: another process resumes the job within about a minute (`PROXCLOUD_JOBS_LEASE_DURATION`). An install wired
without the job store (tools, tests) still builds in the request and answers `200`.

**Login user `root` (password create only).** `adminUser` is sent only with `adminPass`; there is no key-only create
with a login user. When `adminUser` is `root`, the seed sets `disable_root: false` and delivers
`/etc/ssh/sshd_config.d/00-proxcloud-root-login.conf` (`PermitRootLogin yes`) plus an sshd reload as a vendor-data
script part, so sshd offers root's password even when the tenant's `userData` has its own `write_files` or `runcmd`
(cloud-init merges those lists from user-data first). The `users` entry for `root` stays in vendor-data cloud-config: a
tenant `userData` with its own `users` list wins, as for every other login user. Root password login over SSH is
exposed to brute force: prefer a normal user (it gets `sudo`). The console shows a warning when the username is
`root`.

### Servers from disk files

Enable **Servers from disk files** under the Proxmox provider's **New resources** after setting up the import store and [Linux repair CD](cloud-integration.md#set-up-the-linux-repair-cd). This is off by default, even if operators already use the CD. Check `serverImport` in the location's `/init` features. Turning it off stops new requests, not work in progress.

Use the same project permission, location headers and `Idempotency-Key` as for a server from an image. Send `POST /api/v1/project/{id}/cloud` with `data.import` instead of `imageId`:

```json
{
  "type": "SERVER",
  "data": {
    "name": "my-server",
    "flavorId": "small",
    "networkInterfaces": [{"uuid": "private"}],
    "rootVolume": {"type": "ssd"},
    "import": {
      "firmware": "uefi",
      "start": false,
      "disks": [
        {"format": "qcow2", "url": "https://example.invalid/boot.qcow2"},
        {"format": "vmdk", "uploadBytes": 1048576}
      ]
    }
  }
}
```

- Choose a CPU flavor and one private network without DHCP. The optional storage type applies to all disks. The first disk must boot. `firmware` defaults to `bios`.
- Send 1 to 16 self-contained files. Each file and its virtual disk must fit 200 GiB. An optional `checksum` is a SHA-256 or SHA-512 hex digest. The provider accepts one upload at a time. Allow one hour per transfer and 20 hours for the import. Once handover has begun, the worker must resolve it even after a timeout.
- Give either a public HTTP or HTTPS `url` or `uploadBytes` per disk. Links are encrypted and fetched by the job under the image import address rules. Use links that remain valid through uploads and queue time.
- The `202` response gives the server row in `BUILD`. For each upload, send the raw file with its exact `Content-Length` to `POST /api/v1/project/{id}/cloud/{resourceId}/upload-server-disk/{slot}`. Use the returned row `id` and zero-based disk index (`1` for the second disk above). Send one at a time. A repeat cannot replace a completed disk. If a `409` has `errors.details.reason` set to `upload_busy`, wait and retry just that disk on the same server. The console does this while the page stays open. A `502` means that Proxmox did not answer before the transfer: send that disk again.
- Repair sets a private address and disables cloud-init. Use the original guest login and a load balancer for incoming public traffic. Unless `start` is `false`, the server starts after repair. Leave it stopped if the original still runs. After a confirmed repair or start failure, the job removes the staged copy and releases its address and quota. Delete the `ERROR` row and create a new server. If the start result is unknown, the job waits for confirmation. It does not delete the server or start it a second time. If the pool move is refused, the worker retries it automatically once access is restored.
- The project holds CPU, memory and server quota while waiting. Disk quota uses the virtual sizes checked before copying. Normal server and volume charges begin at confirmed handover, including for a server handed over stopped under the plan's stopped-server rules.

### The image with the NVIDIA driver and the server's card

A create or a rebuild with `imageId` `ubuntu-2604-nvidia` or `ubuntu-2404-nvidia` and a GPU is checked against the card
([images/README.md](../images/README.md#the-nvidia-driver)). A refusal makes no server and changes no disk:

| Status | Message begins with | When |
|---|---|---|
| `409` | `The driver image does not support this card` | The card is older than Turing, or not of NVIDIA |
| `409` | `The operator of this site has not turned on the driver image for GeForce cards` | It is a GeForce or Titan card and `config.nvidiaDriver.geforce` of the provider is not `true` |
| `503` | `The host of this GPU model does not answer` | Only while that switch is off: no node with a card of the model could be asked what it is |
| `503` | `The GPUs of this server cannot be read right now` | Proxmox does not show the PCI mapping of one of the server's cards on its node |

A create looks at every card of the flavor's model, and at the chosen ones again right before the server gets them. When their
mapping has another card by then, a create that was answered `202` ends with the server in `ERROR` and the same message. A rebuild
looks at the server's own cards before it copies the new disk, after that, and once more when the server has stopped: if it is
refused only then, the server is started again with its old disk. A flavor without a GPU, every other image and the project's own
images are never refused for this.

### VPN apps (preview)

VPNs use the project app API. Paths below are relative to `/api/v1`; `read`, `manage` and `api_access` refer to `project:cloud_resource` permissions. See the [VPN guide](../web/client/src/docs/content/guides/vpn.md) for enrollment and the [operator guide](cloud-integration.md#vpn-apps-preview) for location prerequisites.

| Method and path | Permission and response |
|---|---|
| `GET /project/{id}/apps` | `read`. Enabled offers only. The VPN offers are named `vpn-tailscale` and `vpn-headscale`, with `group: "vpn"`. Check `locations[].ready` and `why` for each offer. Both need an eligible private network and enforced isolation. Tailscale needs no public address. Headscale also needs a private network with static addresses, a public IPv4 network that the project may use, and a publicly trusted ACME authority as the site's default. Without that authority a check reports the problem `certificate` and a create is refused. |
| `POST /project/{id}/apps/check` | `manage` (and `api_access` for Headscale). Body `{serviceId,data}`. Advisory only: read `problems`, DNS/certificate items and `vpn` with eligible network IDs/names/CIDRs, stranded nodes, and the auto-approver rule or redirect URI when applicable. |
| `POST /project/{id}/cloud?serviceId=<location>` | Same permissions as check. Body `{type:"APP",data}`. `202` returns the new row. Disabled offers cannot be installed. |
| `GET /project/{id}/apps/{rid}` | `read`. Read `resource.data.app.status` for install state, separate from Tailscale join. The `vpn` object reports mode, applied CIDRs/version, external cleanup, sign-in availability, firewall warnings and, for Headscale, route policy (`ready`, `no_rule`, `unknown`). The policy is `unknown` while the app is being changed or its project is suspended. |
| `POST /project/{id}/cloud/{rid}/action` | Same permissions as create. `RETRY` and `SET_VALUES` use the app action envelope `{action,data}`. For `SET_VALUES`, start from `resource.data.app.values` and send the complete set of non-secret values in `data.values`, including unchanged required and fixed fields. Omitted secrets are kept if still stored. To keep a cloud-assigned hostname, send its current `values.hostname` and omit `data.cloudName`. `202` queues work; busy runs can return `409`. An action sent while the portal reads the VPN's state waits for that read, for up to 30 seconds. `UPDATE` needs a shipped newer bundle; v0.20.0 has no Headscale stack upgrade. |
| `POST /project/{id}/apps/{rid}/reveal` | `api_access`. `{what:"logins"}` reveals the generated Headscale administrator; `{what:"log"}` reveals sanitized stages. Audited with `Cache-Control: no-store`. |
| `DELETE /project/{id}/cloud/{rid}` | `manage`, including during project suspension. Retry after resolving any DNS release error. |

Create `data` contains `app`, offered `version`, `name`, attachment `networkId`, and `values`. Set `publicNetworkId` only for Headscale when choosing a public pool. `values.networks` is a nonempty list of at most 16 distinct project NETWORK **row IDs**, not CIDRs or provider IDs. Tailscale defaults to `join: "signIn"`; `join: "key"` takes a write-only, one-attempt `key` (auth key or scoped OAuth client secret, not an account API key). Headscale uses `signIn: "none" | "google" | "microsoft" | "github" | "oidc"`, `adminEmail`, and its selected identity provider fields. For `none`, optionally use `cloudName: true` in `data` instead of supplying a `values.hostname`. External sign-in needs your own DNS-only hostname and the callback shown by check. An `issuer` whose host name has no public IPv4 address is a problem of the field `issuer` in check, create and a settings change that replaces it. The generated administrator password is not a form input. DNS problems and missing route rules are separate to-dos. Headscale Dashboard and Connect links are hidden when DNS does not safely point to this VM.

The attachment and targets must have live, project-owned IPv4 subnets inside the location's enforced tenant pool and in the same supported SDN zone. Customer-gateway networks are not eligible. On Simple, only the attachment can be advertised; a new router goes on the node with the most running members of that network (ties by node name). With no running members, normal placement applies. On VLAN, the site router must route and isolate the selected networks. If scope or placement changes while creating the VPN, check the settings and retry on `409`.

Deleting a selected network or removing any of its subnets returns `409` while the network is desired or still applied by a VPN, including after failed settings. Remove the target and wait for the change to apply, or delete the VPN. `ADD_SUBNET` returns `409` when the network is attached to a VPN and has 64 subnets already, or when the networks selected in a VPN have 64 subnets in total. Tailscale `RETRY` can omit a consumed one-time key; after installation, use interactive sign-in.

**Tailscale status:** `GET /project/{id}/apps/{rid}/vpn/status` requires `read` and returns `Cache-Control: no-store`. `state` is `needs_login`, `needs_device_approval`, `joined`, `unreachable`, `unknown` or `stopped`; `routes[]` has `{cidr,state}` with `approved`, `pending` or `unknown`. `expiry` has `state` (`enabled`, `disabled` or `unknown`) and `at` when enabled. `machinesUrl` goes to the official Tailscale console. `nodeId` is only shown to managers. The first read that sees a new device or account writes the audit event `APP_VPN_JOINED`, with the system as its actor: whoever reads the status did not join it. `APP_VPN_SIGN_IN` names the person who asked for the sign-in. Approval does not imply traffic is permitted by the tailnet. Poll only while waiting for a relevant state or route change, not for expiry alone.

**Tailscale sign-in:** `POST /project/{id}/apps/{rid}/vpn/sign-in` requires `manage` and an installed, idle Tailscale app in an active project. Send `{mode,operationId,expectedNodeId?}` with a UUID for each intentional operation; reuse it when retrying the same operation after an ambiguous response. Modes:

- `open`: get the pending link or start sign-in.
- `renew`: replace the link when login is needed.
- `without-rule`: explicitly drop the prepared account rule/tag and sign in without it.
- `other-account`: confirm the account change and send the current `expectedNodeId` from status.

An ineligible state returns `409`. If no link arrives, `503` includes HTTPS egress guidance. An account change interrupts the VPN; remove the old device in Tailscale yourself. A retry with the same operation ID does not log out a running device again. Success returns `{url}` with `Cache-Control: no-store` over HTTPS. Accept only `https://login.tailscale.com/a/` followed by 8–64 ASCII alphanumeric characters. Open the URL transiently, without an opener or referrer; never log it, store it, relay it or put it in diagnostics. These operations are not exposed through MCP. A resource in another project, or an app of the wrong type for a VPN-specific route, returns `404`.

### A sandbox create that does not fit answers `409`

`POST /api/v1/project/{id}/cloud` with `"type": "SANDBOX"` checks the free capacity of the sandbox cluster before it
writes anything. A GPU, CPU or memory request that no eligible sandbox node can take right now is refused at once
with `409` and a message naming the shortfall, for example `not enough free capacity: 8 CPU and 16 GiB requested; the
most free on one sandbox node is 4 CPU and 8 GiB`, or `not enough free GPUs: …`. The check is advisory (concurrent
creates may all pass; the scheduler stays the authority) and is skipped when the cluster's Nodes or Pods cannot be
read, in which case the sandbox waits as `Pending` and the create answers `503` if it does not start in time. The
E2B-compatible create (`POST /e2b/sandboxes`) answers the same `409`; the node eligibility rules and details are in
[managed-sandbox.md](managed-sandbox.md#31-the-native-api). Sandbox `env` (E2B `envVars`) values are literal; `$$`
and `$(NAME)` do not need to be escaped for Kubernetes. E2B template build `WORKDIR` steps expand build environment
variables. A first relative path without variables requires a known parent template directory (otherwise `400`); see
[Working directory rules](e2b-compat.md#templates).

`POST /e2b/sandboxes/{sandboxID}/timeout` and an extending `POST /e2b/sandboxes/{sandboxID}/refreshes`
can return `409` if the project is suspended or being deleted, or the sandbox is still starting or busy.
`POST /e2b/v2/templates/{templateID}/builds/{buildID}` can return `409` if the build has already started or its parent
changed before launch. If the parent changed, start a new build.

From v0.17.0 there is one more answer where the operator lets the sandbox machines autoscale. A CPU or memory request
that would fit one machine more is not refused at once: the platform adds a machine, the create waits up to 120 s, and
then answers `503 sandbox startup scheduling: no sandbox machine has room yet; one more was asked for and can take up to
45 minutes to open. Try again later`. Send the create again after 25 to 45 minutes, not at once. At the maximum number
of machines, and for a GPU, the answer is the `409`.

### Starting from a named sandbox snapshot

Native and E2B creates by snapshot name or ID (with no tag or with `:default`) wait up to 60 seconds for a
replacement. If it fails or is still pending after the wait, the previous ready build can start instead.
If no build is ready and assembly is still pending, `503` asks you to retry the create, not the capture.

A template change before launch can also return `503` asking you to retry. A quota refusal returns `429` for
templates and snapshots just as for built-ins. That includes the cluster's own quota, which can still count a sandbox
you just deleted: send the create again a moment later. Both responses leave no unused image reference behind.
A reference hold with an operation ID still needs operator recovery.

### Discarding a paused sandbox

`GET /api/v1/project/{id}/sandbox-paused` lists retained pauses, including `state: "discarding"` when cleanup is
pending. `DELETE /api/v1/project/{id}/sandbox-paused/{sandboxID}` returns `204` after snapshot cleanup and billing
archival. If cleanup returns `503`, retry the same DELETE, including after a portal restart. Both routes require manage
access. The E2B sandbox DELETE follows the same cleanup rule. This route answers errors in the usual envelope
(`errors.code`, `errors.message`), the E2B route in E2B's `{code, message}`.

### Pagination

Two paging shapes coexist under the `paging` field:

- **Offset list** — `paging: { limit, offset, total }` (`List` / `Page`). `?limit=` and `?offset=` choose the page
  and `total` counts every row. Without `limit`, or with `0`, a `List` route answers every row from `offset` on; its
  `paging.limit` is then 50, or the number of rows when there are more. A value that is not a number, or a negative
  `offset`, is a `400`.
- **Cursor list** — `paging: { limit, offset, total, nextMarker?, prevMarker? }`
  (`CursorList`); pass the returned `nextMarker` back as `after` to page forward, and `prevMarker` as `before` to go back
  to the page right before this one, where the route takes it.

### HTTP rules and cookie sessions on a load balancer

From [API level](#api-level) 12, `UPDATE_CONFIG` takes ordered host and path rules on `http` and `https` listeners and
cookie sessions on HTTP pools. The level says that the replica which answered knows them, not that the site offers them.
Before you send any:

1. Read the level on **every** replica. An older one drops rules it does not know when it saves.
2. Read `GET /api/v1/project/{id}/resource-types` and take the entry whose `serviceId` is the balancer's. Without
   `lbHttpRouting` there, the site does not offer rules or you may not manage them; `"clear"` allows removal only.

A person or token that may manage the project's cloud resources (`project:cloud_resource:manage`) then does this.
Reading the row needs `project:cloud_resource:read`.

1. Create a load balancer without rules (`POST /api/v1/project/{id}/cloud`, see [Route groups](#route-groups)), or take an
   existing one. A create answers `202` with the row: poll
   `GET /api/v1/project/{id}/cloud/{resourceId}` with the `id` of that row until `status` is `ACTIVE`.
2. For HTTPS, upload or issue certificates and wait until they are active. `GET .../certificates` has their ids. The order
   in a listener matters: the first certificate also serves clients that send no server name or one that none covers.
3. Read the row. Inside the response's `data`, the configuration is `data.loadbalancer`. Copy its `listeners` and `pools`
   into `expected` exactly as read, with `null`, `address`, `stamp` and `certFiles` where the row has them. On a new
   balancer both are `null`.
4. Send both lists whole to `POST /api/v1/project/{id}/cloud/{resourceId}/action`. The action's row is directly in `data`,
   not in `data.result`:

```json
{
  "action": "UPDATE_CONFIG",
  "data": {
    "expected": {"listeners": null, "pools": null},
    "listeners": [
      {"port": 80, "protocol": "http", "pool": "closed", "rules": [
        {"host": "shop.example.org", "action": "redirect_https"}
      ]},
      {"port": 443, "protocol": "https", "pool": "closed", "certificates": ["shop-id", "assets-id"], "rules": [
        {"host": "shop.example.org", "path": "/api/import", "action": "fixed", "status": 503},
        {"host": "shop.example.org", "pathPrefix": "/api", "action": "forward", "pool": "api"},
        {"host": "assets.example.org", "action": "forward", "pool": "api"},
        {"host": "shop.example.org", "action": "forward", "pool": "web"}
      ]}
    ],
    "pools": [
      {"name": "closed", "protocol": "http", "members": []},
      {"name": "api", "protocol": "http", "members": [{"serverId": "101", "port": 8080}],
       "healthCheck": {"type": "http", "path": "/ready"}},
      {"name": "web", "protocol": "http", "members": [{"serverId": "102", "port": 80}, {"serverId": "103", "port": 80}],
       "healthCheck": {"type": "http", "path": "/ready"}, "sessionPersistence": {"type": "cookie", "timeout": 1800}}
    ]
  }
}
```

5. `200` means saved, not in service. Poll the row until its lists are the ones you sent, with the platform's defaults and
   resolved fields added, and `converged` is `true`. `ACTIVE` does not say so, and during a rollout the two appliances of a
   pair can differ. A member with `missing: true`, whose server is gone, keeps `converged` at `false`: send the lists
   without it. `GET_HEALTH` is another question: which members take traffic, those of pools that only a rule names
   included.

**Rules.** At most 16 on a listener, tried in order; the first match decides and nothing after it is tried. A rule has an
`action` and a `host`, a `path` or `pathPrefix`, or a host and one of the two; all it has must match. Any other key, and
one that is `null` or empty, is a `400`. Two rules of a listener cannot have the same conditions. There are no conditions
on headers, methods or the query. Rules route requests; they do not decide who may send one.

- `host`: one DNS name in lower case, without wildcard, port or trailing dot, and no IP address. It is compared with the
  request's `Host`, whose case and port do not count, and not with the TLS server name. A listener with rules answers
  `400` to a request with more than one `Host`.
- `path` is the exact path. `pathPrefix` matches whole segments: `/api` takes `/api` and `/api/v1`, not `/apix`. Both are
  compared with the path as sent: case counts, the query does not, and nothing is decoded, so `/api%2Fv1` is not under
  `/api`. Each is 1 to 200 letters, digits and `/ . _ ~ -`, starts with `/` and has no `//` and no `.` or `..` segment.
  Only the prefix `/` ends in a slash.
- `"action": "forward"` with `pool`, an HTTP pool of this balancer. When no server of it is up or it has none, the answer is
  `503`; no later rule and no other pool is tried.
- `"action": "redirect_https"` with a `host`, on an `http` listener, when the balancer has an `https` listener on port 443.
  The answer is `308` to `https://` and that host, with the path and query kept.
- `"action": "fixed"` with `status` `200`, `403`, `404` or `503`: that status and one fixed word as plain text.
- A request that no rule matches goes to the listener's `pool`, which stays required. Give it a pool without members to
  answer `503`.
- An `http` listener passes `X-Forwarded-Proto` through unchanged until you add the first rule. It then overwrites
  the header with `http` on every forwarded request, including requests to the default pool. If a proxy terminates TLS,
  connect it to an `https` listener to keep the scheme `https`. That listener always sets the header to `https`.

**Certificates.** When you add or change an HTTPS rule with a `host`, move it, or change the certificates of its listener,
one certificate of that listener must be issued, in date and valid for the host (`400` otherwise). For `redirect_https` it
is the listener on port 443.

**Cookie sessions.** `"sessionPersistence": {"type": "cookie", "timeout": 1800}` on a pool keeps a client on the server
it first reached while that server is up. `timeout` is the idle time in seconds, 1 to 86400; `0` or absent means 10800.
The pool must be an HTTP pool that listeners or `forward` rules use, all of them `http` or all of them `https`; on `https`
the cookie is `Secure`. It is named `PCLB_` and the pool's name, and is not passed on to your servers. It is a routing
hint, not an identity, and it does not copy a session from one server to another. A `source_ip` session is kept in the
memory of one appliance and is lost at a reload and when the address moves. When you remove the last listener or rule that
uses a cookie pool, remove its `sessionPersistence` or the pool in the same request, or the answer is `400`.

**When the offer is closed** (`lbHttpRouting: "clear"`), saved rules and cookies keep working, and members, health checks
and certificates can still change. Each listener, by port and protocol, may keep any of its rules in the order they have:
`[A, B, C]` can become `[A, C]` or `[]`, not `[C, A]`, and no rule can be edited or added. A cookie session can be removed,
not added or given another timeout. Anything else answers `409`.

| Answer | Meaning | What to do |
|---|---|---|
| `400` | A rule, cookie, `expected`, member or certificate is wrong, or the configuration is too large. For a rule or cookie the message has the number of the listener, rule or pool, not the value you sent | Correct the request |
| `409` | `expected` is missing or no longer what is saved, the offer is closed, another change is running, or a certificate is still being issued | Read the row, put your change into what it says now and send that with the new `expected` |
| `503` | The site has no key for certificates, or its compute service cannot be reached | Ask the operator, or try later |

After a lost answer read the row first: the change may be saved, and sending the same body again is then a `409`. To undo a
change, send the earlier `listeners` and `pools` with a fresh `expected`. Putting a rule or cookie back is an addition and
needs the offer open. A disabled or suspended project can read the row and use `GET_HEALTH`, but its configuration cannot
change and a waiting change is not applied before the project is active again.

Rules, cookies, health checks and certificates have no charge and no quota of their own. A balancer costs what its
appliances and address cost: the meters `instance`, `instance_traffic`, `volume` and `floating_ip`.

The balancer of a Kubernetes cluster takes no rules: its configuration comes from the cluster's Services. There,
route hosts and paths with an `HTTPRoute` ([managed-k8s-gateway-api.md](managed-k8s-gateway-api.md)).

Do not run replicas below level 12 next to newer ones, and do not go back below it, while a balancer has rules or cookies:
an older version can drop them at its next write and send everything to the listener's `pool`. Remove them first and wait
for `converged`.

### Route groups

Each domain registers its own `Routes()` under `/api/v1` (see `AppRouter` in
`internal/server/server.go`). Major groups:

| Group | Purpose |
|-------|---------|
| `account` | Authenticated user's account/profile |
| `organizations` | Organizations, custom roles, org audit log (`organization:audit`: `OWNER`, `ADMIN` or a custom role with it) |
| `billing-profile` / `bill` | Billing summaries, bills, payments, cards |
| `project` | Projects and their cloud resources (servers, volumes, networks, security groups, keypairs, images (project templates), buckets, public-IP attach) |
| `platform-configuration` | Public platform config (login bootstrap, `projectMetrics` when they are on) |
| `features` | Available feature set |
| `promotion` / `affiliate` | Deposit promos, affiliate program |
| `catalog` | Cloud catalog (flavor categories, image groups) |
| `order` / `project-invites` | Orders and project invitations |
| `admin/**` | Operator console surface (permission-gated) |
| `streaming` | SSE real-time event stream (`/events/{projectId}`); at most 20 open streams per user on one API pod, then `429`. The server asks for the membership again while a stream is open (before an event when the last answer is more than 5 seconds old, and at each heartbeat, every 15 seconds) and ends the stream of somebody who may no longer open it. A stream also ends at the moment the access token or the API token that opened it expires, and when that API token is deleted: open a new one with a fresh token, and stop on `401` or `403`. While the membership cannot be read, nothing is sent |
| `callbacks` | Payment confirmations of the console (customer bearer) and the Web SSO callback (public) |

`GET /api/v1/organizations/{id}/audit` and `/audit/export` under the same organization require membership and
`organization:audit`. Both include `CLIENT_AREA`, `VAULT_APP` and `VAULT_NATIVE` events recorded for that organization,
including previously recorded Vault events. On both routes, `outcome=INTENT` selects records written before a Vault operation
runs, not its `SUCCESS` or `FAILURE` result. CSV and JSON exports have the same visibility and are capped at 10,000 events.
`GET /api/v1/account/audit` shows only the caller's `USER_ACCOUNT` events. These three routes answer `422` when a search takes
longer than 10 seconds: send a shorter period with `from` and `to`, or fewer filters. Operators with `admin:audit:read` can search and
export across interfaces from `/api/v1/admin/audit`; operator-only diagnostics are not returned by customer endpoints.

The portal's version: `GET /api/v1/admin/me` always answers `version` to an operator, and `maintenanceOff: true` while the
[maintenance jobs](jobs-scheduling.md#maintenance-jobs) are switched off.
`GET /api/v1/init/{projectId}` answers it to the members who read the project's cloud resources, unless the
operator turned off `branding.showVersion` of the platform configuration (System → Platform); then the key is absent.
It is `X.Y.Z` or `X.Y.Z-rc.N` in a release image and in an image the installer builds from an unmodified checkout of
a release tag, `X.Y.Z-dev+<short commit>` in an image built from another commit, and `X.Y.Z-dev` in a build that was
not told its commit (`go run`, a plain `docker build`). No route that answers without a sign-in names it.

Deleting a project: `DELETE /api/v1/project/{id}/now` (and the operator's
`DELETE /api/v1/admin/project/{id}/now`) only flags the project; the deletion job
of the scheduler tears its cloud resources down and removes it. While the scheduler
is off (`PROXCLOUD_JOBS_SCHEDULER_ENABLED`, and no debug triggers) the call answers
`409` and changes nothing, instead of leaving the project `DELETE_IN_PROGRESS`.
A project scheduled for deletion, being deleted or deleted refuses a rename, a change
of its members, organization, billing profile, quotas or networks, and a new
invitation (`409` "This project is being deleted"); a scheduled one takes them again
once its deletion is cancelled. The teardown removes the project's invitations and
cancels their queued mail. While the project's Managed Vault holds secrets or keys, the delete routes (with the grace
period, `/now`, the operator's two and `DELETE /admin-api/v1/projects/{id}`) answer `409` until the request confirms
both numbers: `?vaultSecretCount=3&vaultKeyCount=1`. The message names them, and so does `errors.details` outside the
Admin API. The scheduled delete stops every login at once and keeps the data for the five minutes of the grace period;
a cancelled one keeps the data, but the logins from before it have to be issued again. The teardown deletes each Vault
namespace once, after the final charge, and goes on when the last one is gone. If teardown leaves resources with a
retryable deletion path, the job keeps the project `DELETE_IN_PROGRESS` and retries after 10 minutes, then 30 minutes,
then hourly. `project_deletion_incomplete` logs the next attempt time. While the teardown only waits for work that is under way, such as a
cluster release or another network change, the job looks again every minute and logs no alert. Once the schedule is more than four
hours ago, each such look logs an error with the same alert and what it waits for. If only resources with no safe deletion path remain,
the project stays `DELETED` and the alert asks for operator action. `DELETE /admin-api/v1/projects/{id}` can queue a retry
without waiting for the delay, but does not bypass ownership checks or holds, repeat the final charge, or send another notice.
While an object store cannot revoke the project's credentials, or a Proxmox provider cannot remove the project's VMs or
cannot see one of them, the project stays `DELETE_IN_PROGRESS` and the job keeps its existing retry behavior.
The operator reads the reason per provider in `provisionFailures` (`GET /api/v1/admin/project/{id}`) and
`provision_failures` (Admin API). It is gone once the buckets or VMs are. A NAS whose file shares are not known to be gone
keeps the project waiting in the same way, with its reason there. So does an object store or a Proxmox provider on which the
project's provisioning failed or was cut off before the project was attached: it may hold the project's store user or pool.
That entry stays until the project is gone. The deletion ends when the provider answers, or is removed from the platform.
While an image may still be being uploaded to the container registry, a project in `DELETE_IN_PROGRESS` carries
`deletionWait` (`GET /api/v1/project` and `GET /api/v1/project/{id}`; `deletion_wait` in the Admin API) with `reason`
`REGISTRY_UPLOADS`, a `message` and `until`, at most half an hour ahead. A project that nobody could push into shortly
before does not wait. Charging stops at the delete, not at the end of the wait.

A customer's bills: `GET /api/v1/bill/{billingProfileId}` (list) and `GET /api/v1/bill/{billingProfileId}/{billId}`
answer `sentAt`, the instant the bill was issued, and `dueAt`, the instant it is due (RFC 3339), on a `SENT` or `PAID`
bill. A bill keeps its `dueAt` once paid; one that was fully covered when it was issued has none. An `OPEN` bill has
neither, also when an operator moved it back to `OPEN`. Both can be missing on a bill that an operator set to `SENT` or
`PAID` by hand: only the send job stores them.
`createdAt` is when the bill was opened, not its issue date.

For `SENT` and `PAID` bills, `grossAmount` includes tax on the adjusted net rounded to two decimal places before
tax, as for collection. It covers the full invoice before payments. `netAmount` retains its precision. An `OPEN`
bill's provisional gross uses the unrounded net.
An issued bill uses the tax rates it was issued with. One issued before version 0.17 uses the rates that were in effect
when it was issued, as they were stored when 0.18 first started. An `OPEN` bill uses the customer's current ones.

Price-plan rule usage: `GET /api/v1/admin/price-plan/rule/{id}/usage` (`admin:price_plan:read`; `404` for a rule
that does not exist) answers `{ruleId, ruleName, openBillsCount, totalAppliedAmount, currency}`. `openBillsCount` is
the number of bills in status `OPEN` on which the rule's applied amounts (its `appliedPricePlanRules` entries on the
bill's items) add up to more or less than zero; `SENT` and `PAID` bills do not count, nor a bill where the rule holds
0 (a rule that rates to 0 is recorded on an item only when another rule charges that item). `totalAppliedAmount` is
the sum of those entries' `appliedAmounts[].netAmount` over the open bills: what the rule's prices and modifiers
rated, unrounded, before the item's monthly cap, price adjustment rules, savings discounts and tax. It can be higher
than the bill's lines: an item stops at its monthly cap (a resource resized mid-month, say), while the rule's
amounts keep what each charge rated. `currency` is the base currency (`billingConfiguration.baseCurrency`) the
amounts are in, whatever a bill's invoice currency; it is empty when no billing configuration exists.
`GET /api/v1/admin/price-adjustment-rules/{id}/usage` answers the same `currency`. A rule that has not charged an open
bill answers `0` and `0`. Nothing else reads these numbers: deleting or changing a rule does not.

Networks on a Proxmox provider: `POST /api/v1/project/{id}/cloud` with
`{type: NETWORK, data: {name, cidr?, enableDhcp?, snat?, gatewayMode?}}`. For `gatewayMode` see
[Networks with your own gateway server](#networks-with-your-own-gateway-server). `snat` defaults to
`true`, except in a `vlan` zone, where Proxmox does no DHCP and no SNAT: both
flags default to `false` there, the answer says `dhcp: false` and `snat: false`,
and `true` for either is a `400` (so are the actions `ADD_SUBNET` and `SET_SNAT`
with `snat: true`). The `gateway` of such a network is the address the site's
router holds.

`name` is one line in any language, without `:` and `;`; anything else is a
`400`. A name of up to 40 characters always fits, a longer one as far as
Proxmox can store it (about 220 plain letters and digits), else a `400` says it
is too long.

`enableDhcp` follows the zone as Proxmox has it, read at the create: it defaults
to `true` only where the zone runs a DHCP server (a `simple` zone with
`dhcp: dnsmasq`, which is how ProxCloud creates one unless its config says
`"dhcp": false`). In every other zone (EVPN, VLAN, a `simple` zone without a
DHCP server) it defaults to `false`, no DHCP range is written on the subnet, and
`enableDhcp: true` is a `400` that says the zone has no DHCP server; servers
there get a fixed address the platform assigns. The `dhcp` a network answers, at
the create, after a subnet action and at every sync, is `true` only when its
subnet has a DHCP range and its zone runs a DHCP server. Up to v0.8.0 it
followed the zone's configured kind and the subnet alone, so a network in a
`simple` zone made without DHCP, or in an EVPN zone, answered `dhcp: true`; a
sync corrects such a row. The DHCP range those subnets still carry is left in
place: it does nothing without a DHCP server in the zone, and removing it would
take an SDN apply on a running site.

A create, a `DELETE` of a network and the actions `ADD_SUBNET`, `REMOVE_SUBNET` and
`SET_SNAT` answer one of two `409`s when the site cannot take a network change now:
`Another network change is being applied — retry in a moment`, and `Network changes
are paused on this site until its operator finishes a repair. Try again after that.`
The first carries `Retry-After: 5`: a site applies one network change at a time. A request
that meets another change waits for it for up to 20 seconds and answers this `409` only
when the site is still busy then. It staged nothing while it waited, so the same request
can be sent again after 5 seconds. Requests that wait together are not served in the order
they came. The second carries no `Retry-After`: only the operator ends it,
and its reason is on the provider (`config.networkChanges`, below). A
`SET_SNAT` to the value the subnet has already answers `200` and applies nothing.

A project can add up to 128 subnets on each Proxmox cluster, counted across all its networks.
Creating a network or calling `ADD_SUBNET` at this limit returns `409` without staging a change.
Existing networks can still be updated or removed.

`SET_SNAT` with `snat: false` answers when Proxmox has applied the change, and the subnet's servers lose their way out,
open connections included, within a minute after that. Proxmox itself leaves its NAT rule on the nodes: this needs
ProxCloud's [clean-up script](cloud-integration.md#leftover-snat-rules) on every Proxmox node. Without it the servers keep
their outbound internet although the answer says `snat: false`, and the API cannot tell whether the script is there.

<a id="project-public-network-policy"></a>Project public-network policy: `GET /api/v1/project/{id}/public-networks` lists
the external (public) networks the project is allowed to use, and
`PUT /api/v1/admin/project/{id}/public-networks` (operator console surface) sets
the project's `publicNetworkIds` allow-list. `null` or an omitted field allows
all public networks; `[]` allows none. A bare `networkId` allows that network
on every attached provider that has it. `serviceId/networkId` allows it only
on the named provider. Both forms can appear in the same list. The GET answers a
person who can see the project, and a [project token](#project-tokens) of level `read`, `manage` or `full`
(before API level 3 a token got `404`). Each row is `id` and `name`. The GET response
and the `networkId` in a server action still use bare network IDs. For more than one Proxmox provider, the operator console saves specific selections as `serviceId/networkId`. Older API versions ignore qualified entries. After rollback review and save the allow-list again, checking that a bare ID does not grant unintended access on another cluster.

There are no floating IPs on Proxmox: public reachability is the
server action `ATTACH_PUBLIC_NETWORK` / `DETACH_PUBLIC_NETWORK` on
`POST /api/v1/project/{id}/cloud/{resourceId}/action` (body data `networkId`). It
adds (or removes) a second NIC (`net1`) on the admin-designated bridge with one
address from that network's pool, pinned by the VM firewall's ipfilter
(`internal/platform/project/cloud_network_pve.go`). The network must be in the
project's allow-list. Attaching again while the NIC is plugged answers 409 and
leaves it alone; an address held by a NIC that never got plugged is plugged.
A running server that does not take the NIC (it still boots, for example) answers 409: the change is taken back and
the address that was allocated for it is free again. Repeat the attach once the server has booted, or stop it first.
Deleting the `FLOATING_IP` row of the address is the same detach. When the address was an earlier server's and another
server has its number now, only the address goes. Attach, detach and that delete wait for each other on
one server; a delete answers 409 when another action still runs on the server after a minute.

For a server address, `data.floatingIp.server_row_id` on the `FLOATING_IP` row identifies the original server row
when known. The VM number in `server_id` can be reused.

Security group rules on a Proxmox provider: actions on
`POST /api/v1/project/{id}/cloud/{resourceId}/action`, where the resource is a
`SECURITY_GROUP` (`internal/platform/project/cloud_writes_pve.go`). A group is an
allow list for inbound traffic. Nothing here is lab-verified on PVE 9.2 in this
form; the tests run against a fake Proxmox.

A project is limited in what it writes into the cluster's firewall configuration, which every project's rules are
read from: 10 security groups and 100 rules in them, unless the project's quota or the provider's default quota says
otherwise (`securityGroups`, `securityGroupRules`; each key by itself: the project's, else the provider default's,
else the built-in number; never unlimited). The count is read from Proxmox under a lock per project, held until the
write is done. The project's `default` group and a Kubernetes cluster's group are the platform's and are not counted,
nor are the rules the platform wrote into them; for a rule added to one of them, that group's rules count with the
project's own. So the rule limit bounds the project's own groups, and each platform-made group by itself: with
`default` alone a project can hold up to twice the limit (100 in its own groups and `default` filled to 100), and
up to the limit more for each cluster's group. Creating a group or adding a rule beyond the limit answers `409`
(`Quota exceeded for securityGroupRules: 100 in use, 1 requested, limit 100`) and nothing reaches Proxmox; `503`
when the count cannot be read. A project that already holds more keeps everything and is refused the next add. A
group's `name` (at most 64 characters) and a rule's `description` (at most 255) are one line without control
characters, or the answer is `400`.

Every write to that configuration goes to Proxmox one at a time per provider. When Proxmox answers that its own lock
of the file timed out (`500 cfs-lock 'firewall-cluster' error: got lock request timeout`), nothing was written and
the write is sent again, up to three times; after that a group create, `ADD_RULE`, `UPDATE_RULE`, `DELETE_RULE` and a
group delete answer `409` with `The firewall is busy with other changes. Try again in a moment`. That answer carries
`Retry-After: 5` where the refused write was the first one of the request, so nothing was made or removed and the
same request can be sent again: a group create, `DELETE_RULE`, whose first write is the delete of the rule, and
`ADD_RULE` and `UPDATE_RULE` with `remoteIpPrefix` or no remote, where the new rule is the first write. It carries no `Retry-After`
on `ADD_RULE` and `UPDATE_RULE` with `remoteGroupId`, where the member set of that group is written before the rule,
and on a group delete, which removes the rules first: read the group before you repeat one of these. An `UPDATE_RULE`
whose new rule went in and whose old rule could not be removed says so in its own `409`, without `Retry-After`.

The rule actions and a group delete first wait up to 30 seconds for the provider's other security group changes.
When that wait runs out, `ADD_RULE`, `UPDATE_RULE`, `DELETE_RULE` and a group delete answer `409` with `Another
firewall change is running. Try again in a moment` and `Retry-After: 5`, whatever the rule: the request had not
started.

After a rule add, edit or delete the API reads that group again. At API level 4 the successful action returns `result.rules`, the
firewall's list in `LIST_RULES` format, even if the cache write failed. Use the new rule IDs for the next change.
`[]` means the group is empty. `"unavailable"` means the write succeeded but the API could not read the list back.
Treat a missing `rules` field like `"unavailable"`. In either case, read the group rather than repeating the write.
The egress `result.warning` is unchanged.

`GET /api/v1/admin/service/{id}/firewall-size` (`admin:service:read`, a Proxmox provider; `400` for another kind,
`502` when Proxmox cannot be read) answers `{"lines": n, "warnAbove": 5000}`: the rules and IP set entries of the
cluster's firewall file, the cluster's own rules, every group's and every set's, whoever made them, read live with
one request per group and per set. The provider's Quota tab shows it, with a warning above `warnAbove`: the size at
which the growth measured on the lab's three nodes reaches 10 s to enforce a change (measured up to about 2,700; to
be measured again on a real cluster).

A group is created with `POST /api/v1/project/{id}/cloud`, type `SECURITY_GROUP`, data `name` and, optionally,
`description` (one line of at most 255 characters without control characters, or `400`). The description is kept on
the portal's row (`data.securityGroup.description`) and is not sent to Proxmox, whose one comment per group holds
the project and the name; every sync carries it over the fresh read. It is set at the create and there is no action
that changes it. A group made in Proxmox itself, or before v0.14.0, has an empty description.

A Proxmox server create from an image or ISO (`POST /api/v1/project/{id}/cloud`, type `SERVER`) also accepts optional
`data.securityGroupIds`: a non-empty JSON array of unique exact external group IDs (`g` followed by seven lowercase
letters or digits) that the project owns on that provider and that are not Kubernetes worker groups. It cannot be
combined with `securityGroupNames`; a `null`, malformed, missing or foreign ID is a `400`, with no fallback to a
display name or the project's default group. `securityGroupNames` keeps its existing name-or-ID lookup and default
fallback. The resolved group IDs are stored in the server create's durable job record. This field does not apply to
disk-file imports. It needs [API level](#api-level) 8: an older API ignores the field and uses the default group.

- `LIST_RULES`: the rules, from the cache row. Each has `id`, `direction`
  (`ingress` or `egress`), `protocol`, `port_range` (`22` or `8000:8100`),
  `remote_ip_prefix` (the source of an ingress rule, the destination of an egress
  rule), `description` and `pos`. A rule that allows one ICMP type also has
  `icmp_type` (the number `ADD_RULE` took), `icmp_code` when the rule names a
  code, and `icmp_type_name` (the name Proxmox stores, such as `echo-request`);
  a rule without an ICMP type has none of the three. The `id` is
  `<group>-<position>-<fingerprint of the rule's content>`: it names that rule at
  that position and stops matching when the rule moves or changes. The
  fingerprint covers the ICMP type, so the `id` of a rule that has one (until
  v0.14.0 only a rule made in Proxmox could) is not the one v0.13.0 listed; the
  `id` of every other rule is unchanged.
  A rule made with `ADD_RULE` is an enabled allow rule and has those keys alone.
  A rule an operator made in Proxmox can be something else, and is listed with
  what makes it so, each key present only when it applies: `action` (`DROP` or
  `REJECT`; absent means allow), `enabled` (`false` for a rule switched off in
  Proxmox,
  which filters nothing; absent means in force), `macro` (a Proxmox macro such as
  `SSH`, which stands for the protocol and ports), `source_port`,
  `local_ip_prefix` (the address on the server's own side that the rule is
  limited to), `icmp_type_name` without `icmp_type` (an ICMP type `ADD_RULE`
  does not take: Proxmox's `any`, a name outside the six below, or a type on
  another protocol), and a `direction` that is Proxmox's own word when it is neither
  inbound nor outbound (`forward`). Such a rule can be deleted here and cannot be
  edited (`UPDATE_RULE` below). One rule the platform writes itself is listed
  this way too: in the group of a Kubernetes cluster, the rule for LoadBalancer
  Services carries `local_ip_prefix` with the cluster's MetalLB addresses (it
  admits traffic to those addresses alone). A client that shows rules must show
  `action` and `enabled`: without them a DROP reads as an opening. The client
  console shows them in an Action column and offers no edit for such a rule.
- `ADD_RULE`, data `direction` (`ingress`, the default, or `egress`), `protocol`
  (a string: `tcp`, `udp`, `sctp`, `icmp`, `gre`, `esp`, `ah`, `ipencap`, `ospf`
  or `udplite`, or the number of one of them as text, `"6"`, `"17"`, `"132"`,
  `"1"`, `"47"`, `"50"`, `"51"`, `"4"`, `"89"`, `"136"`; absent or empty for any;
  the rule is stored and listed under the name),
  `portRangeMin` and `portRangeMax` (whole numbers from 1 to 65535, destination
  ports; they need `tcp`, `udp` or `sctp`), `icmpType` and `icmpCode` (whole
  numbers; they need `icmp`; see below), `remoteIpPrefix` (an IPv4 CIDR without
  host bits, or one IPv4 address; absent for anywhere; an IPv6 value is a `400`
  that says so, because networks are IPv4 only), `remoteGroupId` (in place of
  `remoteIpPrefix`: the remote is the servers of a security group of the
  project; see "Rules by group" below), `description`. Every rule is an
  allow rule. Any other key is a `400` that names it (`action`,
  `log`, `priority` and the rest: the provider cannot honour them, and dropping
  one would store a wider rule than asked), and so is a value that fails the
  checks above. What only Proxmox refuses comes back as a `400` with its text.
  An egress rule is stored with the CIDR as its destination. It restricts a
  server's traffic only on a server whose outbound policy is `deny`
  (`SET_EGRESS_POLICY` below); on every other server outbound traffic is open.
  The answer of an egress `ADD_RULE` or `UPDATE_RULE` carries `result.warning`,
  which says on how many of the group's servers the rule is enforced ("Enforced
  on 1 of 3 servers that use this group. ..."): a server counts when it is
  `deny` and its last read found it filtered (`egressEnforced`).

  **Protocols.** The ten above are the ones written into a group on the lab
  (Proxmox VE 9.2) and read back as rules of the node firewall. Proxmox's own
  API takes every name and number of a node's `/etc/protocols`; the others are
  refused here with a `400` until a lab run shows what a node makes of them,
  because the rule lands in the one firewall file every project shares. Three
  refusals have a text of their own: `vrrp` and `112` (the adverts between a
  load balancer's two appliances are admitted by the platform's own rule),
  `icmpv6`, `ipv6-icmp` and `58` (networks are IPv4 only), and `ipip` (on
  Proxmox that name is protocol 94; IP in IP, protocol 4, is `ipencap`). GRE:
  the node firewall drops a protocol 47 packet whose header does not read as
  GRE version 0, whatever the rule says.

  **ICMP types.** With `protocol: "icmp"` and no `icmpType` the rule allows
  every ICMP message, as before. `icmpType` narrows it to one type with every
  code: `0` echo reply, `3` destination unreachable, `8` echo request, `11` time
  exceeded, `13` timestamp request. `icmpCode` is taken in one pair only:
  `icmpType: 3, icmpCode: 4` (fragmentation needed). So "allow ping and nothing
  else of ICMP" is `{"protocol": "icmp", "icmpType": 8}`. Proxmox stores an ICMP
  type by name, not by number, and has a name for a whole type or for one type
  and code; the six are the names written on the lab and read back as rendered
  rules (an echo-request rule let echo requests in and no other ICMP message).
  Any other type or pair is a `400` and is not written under the nearest name,
  which would allow more than was asked: `icmpType: 8, icmpCode: 0` is refused
  (the name stands for every code of type 8), and so is `icmpType: 3,
  icmpCode: 1`. `icmpType` or `icmpCode` with another protocol, or `icmpCode`
  without `icmpType`, is a `400`.
  **Rules by group.** `remoteGroupId` is the id of a security group of the same
  project (the group's own id or the id of its row; `remoteIpPrefix` with it is
  a `400`). An inbound rule then allows traffic from the servers that use that
  group, an outbound rule names them as the destination, and the rule stays
  right when a server joins or leaves the group or is replaced. A group of
  another project, or one that does not exist, is a `404`. `LIST_RULES` shows
  such a rule with `remote_group_id` and an empty `remote_ip_prefix`; send
  `remoteGroupId` again in an `UPDATE_RULE`, which replaces the whole rule.

  It works **only on networks whose addresses the platform assigns** (a network
  without DHCP: an EVPN or VLAN zone). There a server is a member by the one
  address the platform gave it, and its own filter keeps it from sending from
  any other. On a network with DHCP, which is the kind a site makes by default,
  Proxmox hands the address out and a neighbour on the network can send from
  it (lab: 40 of 40 tries), so nothing there can be let in by membership:
  - `ADD_RULE` and `UPDATE_RULE` with `remoteGroupId` answer `409` while a
    server that uses the named group is on a network with DHCP; the message
    names the server.
  - `ADD_SECURITY_GROUP`, and a server create that names the group, answer
    `409` for a server on a network with DHCP while a rule names that group.
    For a server created without a choice of groups this is the project's
    `default` group.
  A server's public address is never a member: a rule by group matches its
  private address alone. The group of a Kubernetes cluster can be named too;
  its members are the addresses reserved for the cluster's workers. A group
  cannot be deleted while a rule of another group names it (`409` that names
  the rule and its group). How it is kept: `docs/cloud-integration.md`,
  "Firewall". A new or removed member acts within one firewall cycle of the
  node (the lab measured at most 6 seconds for a set's entry). A connection
  that is already open is not expected to be cut when its member leaves: the
  lab measured that for a deleted rule (10 of 10 stayed), not for a set's
  entry.
- `DELETE_RULE`, data `ruleId` (the `id` from `LIST_RULES`). Without `ruleId` the
  answer is `400`; `pos` is no longer taken, because a position names whatever
  rule sits there now. When no rule of the group has that id any more (a rule was
  added or deleted since the list was read, or the id is of the shape
  `<group>-<position>` that v0.8.0 listed) the answer is `409`, nothing is
  deleted and the cache row is refreshed: list the rules again and repeat the
  delete with the current id. The delete also sends Proxmox the digest of the
  rule list it was checked against, so a change between the check and the delete
  is refused by Proxmox and answered `409` too.
- `UPDATE_RULE`, data `ruleId` (the `id` from `LIST_RULES`) and the fields of
  `ADD_RULE`: the edit of a rule, as a delete and an add in one action. The new
  rule passes the same checks as in `ADD_RULE`, so an edit cannot store what an
  add refuses. Proxmox has no call that swaps a group rule for another, so the
  API adds the new rule first and then deletes the old one: there is no moment
  without either, and a refused add leaves the old rule as it was. A `ruleId`
  that no rule has any more is a `409` and nothing is written. When the group
  changes between the add and the delete the answer is a `409` whose message
  says that the new rule was added and the old one is still there; the cache row
  is refreshed, so the list shows both. An edit that changes nothing writes
  nothing. The edit replaces the whole rule: a field that is left out is not
  kept, so an edit of a rule with an ICMP type that sends no `icmpType` stores
  a rule for every ICMP type. A rule with one of the six ICMP types above is
  edited like any other. A rule made in Proxmox that holds what `ADD_RULE` cannot express (an
  action other than ACCEPT, a source port, a port list, a macro, an ICMP type
  outside the six or on another protocol,
  a remote on the near side, or the rule switched off) is not edited: the answer
  is a `409` that says to delete it and add a new one, because the edit would
  drop those settings. Not
  verified on a lab. An edit takes the project's lock and is allowed at the rule
  limit (the group holds one rule more for a moment); above the limit it answers
  `409`, as an add does.

A group is put on a server and taken off it with the server actions
`ADD_SECURITY_GROUP` and `REMOVE_SECURITY_GROUP` (the resource is the `SERVER`;
data `securityGroup`: the group's id, cache id or name; an id wins over another
group's name, and a cache id whose group is gone from Proxmox is a `400`). Both answer `409` on a
worker node of a Kubernetes cluster (its one group is the cluster's) and on a
load balancer's server (its rules are the listeners'); the second refusal is
also made inside `pve.Service.AttachSecurityGroup`, for every caller. From v0.19.1
both also answer `409` while a restore of the server runs: it ends with the
groups the server had when it began.
`REMOVE_SECURITY_GROUP` deletes the server's rule that references the group, by
position, and sends Proxmox the digest of the rule list that position was read
from. When the server's rules changed in between (another group was attached)
the answer is `409` (`The security groups of this server have changed. Refresh
the list and try again`) and nothing is removed; before, the delete went to
whatever rule had moved to that position.

Deleting a group (`DELETE /project/{id}/cloud/{resourceId}` on its row) is
refused with `409` while any VM of the project references it, naming every one
(`This security group is in use by servers web, db. Detach it first`), while a
VM outside the project does (named by its VM ID alone, for the operator), while a
server or an image of the project is being copied, while the unfinished VM of a copy
that was cut off is still there (from v0.20.0; the text has its VM ID, and only
[the operator can remove it](cloud-integration.md#a-clone-that-was-cut-off)), and
while a VM that the portal sees cannot be read. That counts for every VM of the
site: while a node is down, no group can be deleted until the node is back or was
removed from the cluster. Once Proxmox lists the node as
offline, the refusal does not wait for it. Proxmox would delete it all the same,
and the node of a server left naming it stops applying firewall changes. The
check and the delete hold the lock that `ADD_SECURITY_GROUP` and a server's
create take, so an attach and a delete at the same moment never both succeed.

**Server backup capability.** `GET /api/v1/init/{projectId}` returns project features by provider ID. On a
Proxmox provider, `serverBackups` means a backup store is configured, so clients can offer archive listing,
restore and delete. `serverBackupCreate` is present only when the configured store was last detected as shared,
accepting `backup` content and active on at least one node. `CREATE_BACKUP` checks live storage and may still answer
`409` if the store is ineligible, unavailable on the server's node, or has insufficient room there.

By default, deleting a server on a Proxmox provider (`DELETE /project/{id}/cloud/{resourceId}`
on its row) destroys the VM, its boot disk and its backups, and **keeps its data
volumes**, attached and detached alike: each stays in the project as a detached
volume (`available`, with a new `externalId`), still billed and still counted in
the disk quota until it is deleted itself. It keeps its resource id and the
name it was given. It gets a new resource id, as it always did before, and is
named after its disk (`vm-<vmid>-disk-N`, where `<vmid>` is the VM that holds
the project's detached volumes on that node, not the deleted server), when its
row cannot follow the disk: for example a type change or an attach of that
volume is under way, or that VM cannot be read after the delete.
A data volume that a snapshot of the server names cannot be kept this way: the delete answers `409`
and asks to delete the snapshots first, with the server unchanged.
`?deleteVolumes=true` destroys the data volumes with the server. If a volume
cannot be kept the server is not deleted. When keeping volumes, ProxCloud uses the
drive's `media` option, not its storage or filename, to distinguish data disks
from CD drives such as cloud-init and seed ISOs. It checks disk metadata before
removing protection and again before moving volumes. Before destroying the VM,
it checks that the VM is still visible and that no data disk remains in its
configuration. A late refusal can leave the VM stopped, with protection or
backups already removed.

The delete answers `409` and changes nothing while the platform cannot see the server's VM and its number is still in
use. The operator has to check the permissions of the platform's Proxmox token
([vm-inventory-safety.md](vm-inventory-safety.md#a-vm-the-portal-cannot-see)). A server whose VM is really gone is deleted
as usual.

**Delete only if the server has no backups.** Use
`DELETE /api/v1/project/{id}/cloud/{resourceId}?type=SERVER&ifNoBackups=true`.
This applies only to a confirmed Proxmox server in the project. Specify `ifNoBackups` once,
as `true` or `false`; malformed or repeated values return `400`. Omitting it or sending `false`
keeps the default behavior above. `deleteVolumes=true` still opts into deleting data volumes;
it does not override the backup guard.

- `409` with `errors.details.reason` equal to `server_has_backups` means the configured store holds
  a backup of this server. A pending handover, active rebuild or busy VM can also cause a conflict.
- `503` if the configured backup store, inventory or visibility cannot be verified. Neither a backup
  conflict nor an inconclusive inventory starts retirement. A missing store is not an empty store.
- `202` on success. Guarded retirement never purges archives or falls back to the ordinary delete.
  After retirement starts, failure is not a rollback: a moved volume or an unconfirmed destroy may
  need [reconciliation](pve-server-backup-guard.md). Do not retry without the guard.

To bind deletion to a previous observation, also send `ifServerUUID` once, using the canonical lowercase,
nonzero `data.pveUUID` from the server detail response. Verify that `data.server.networkIds` and
`data.server.securityGroupIds` are both available on that same read. Specify `type=SERVER`,
`ifNoBackups=true` and the explicit compute service (`x-service-id` or `serviceId`, both must agree if given).
Omit `deleteVolumes` or set it to `false`. Invalid combinations return `400`. If the service or stored UUID
no longer matches, the API returns `409` with `errors.details.reason=server_identity_changed` before contacting
Proxmox. The normal guarded preflight still compares the stored and current VM UUIDs and checks backups.

Older servers can ignore unknown query parameters and delete backups or a replacement VM. There is no new API
level for these options. Verify support for each one on **every** API replica before use, including during upgrades.

**Proxmox server rebuild.** `REBUILD` with `data.imageId` answers `200` with the usual `data.result` server
resource when the request is accepted. `data.server.status` on that resource is `REBUILD`; GET and list show
it until the job finishes. Poll the server rather than keeping the action request open. Validation errors
still use their existing HTTP statuses. An image whose template uses UEFI answers `409` on a server that uses BIOS: a
rebuild keeps the firmware. A rebuild uses a copy of the image on the server's node if one exists. Otherwise, cloning
from another node requires shared storage for the image and the server's boot disk. Without it, the API returns `409`
before queuing the job or changing the server. Create a new server from the image instead. While the job runs, delete
and conflicting actions answer `409`.
A rebuild starts the server, also one that was stopped. After a failed job, the server's
`data.server.fault.message` describes what happened, and the server is back on its old disk. If it was running
before and does not start again, the job ends, the server is left as it is, and the message says so. The reported
power state is not a guest health check.

**A rented physical server is no virtual server.** Its row has the type `BAREMETAL_SERVER` and the shape of a `SERVER`, with
the machine class as its flavor. It exists from the delivery to the return of the rental, or until its port was cut off after a change from outside. A
delete and every action of a virtual server answer `409` and change nothing: use the [routes of physical
servers](#physical-servers).

**A machine of a Kubernetes cluster is not deleted as a server (from v0.18.0).** The workers of a project's clusters are
servers of the project. Deleting one there would take the node away without the cluster's knowledge, and nothing would
replace it. The delete answers `409` and changes nothing, and so do the three actions that give the VM another disk,
`REBUILD`, `ROLLBACK_SNAPSHOT` and `RESTORE_BACKUP`:

```json
{"errors": {"code": 409, "message": "This server is a machine of Kubernetes cluster prod. On the cluster's page, replace the machine or lower the count of its node group instead. If the group was removed, …",
  "details": {"reason": "cluster_machine", "clusterId": "6a5f…", "clusterName": "prod"}}}
```

- `clusterId` is the `id` of the cluster's cloud resource. What to do instead is its action `REPLACE_MACHINE` or
  `SET_NODE_GROUPS` with a lower count. `machine` is the name of the Cluster API Machine: the server's name, unless the server
  was renamed (then `kubectl get nodes` or the operator's Machines view has it). A suspended project may do neither: stop the
  machine, or delete the cluster.
- A machine of a node group that was removed can be neither: it goes with the next `SET_NODE_GROUPS` or `UPGRADE` of the
  cluster. If it stays after that, only the operator can remove it
  ([managed-k8s.md](managed-k8s.md#a-node-group-that-is-removed)).
- The VM's own tags decide, read from Proxmox at the request and again at each step of the operation. While Proxmox does not
  answer, or answers without the VM's data, the request is a `502`; a `409` while the server's host does not answer; a `503`
  while the project's clusters cannot be read. Nothing is deleted then.
- Proxmox gives the number of a deleted VM to the next one. When that happens while the request waits, it ends with a `409` and
  the other VM is not touched.
- A machine whose cluster the project no longer has is deleted like every other server. Deleting the cluster, the project or
  the organization takes the machines with it, as before.
- Every other action stays: power, console, resize, rename, making and deleting backups and snapshots.
- The row of such a server has `server.k8sCluster`, the `externalId` of its cluster (`pc-c-...`), absent on every other server.
  After an upgrade the next sync writes it. It can name a cluster that is gone.

**`RESTORE_BACKUP` and the server's volumes.** Proxmox can give the restored disks other names. Each `VOLUME` keeps its `id`, its
name and its bill, and gets the `externalId` of the disk that has its data. `formerExternalIds` (`externalId`, `from`, `until`)
lists the ones it had before. Between an `until` and the next `from` (or `externalIdSince`) the portal does not know which of
the two the disk had, and a restore of a backup from that time answers `409`. `restoringSince` is set while a restore runs, and stays when the portal does not know how it
ended. Until it is gone, a change of the volume answers `409`. A failed restore answers `409`, and the message says
whether the disks are as they were, are gone, or are not known.

**A server that moves to another node.** Proxmox renames disks on local storage in a move. Each `VOLUME` keeps its `id`, name and
bill and gets the `externalId` of the disk that has its data, with `formerExternalIds` as after a restore. A change of a volume
answers `409` when its server was moved and the disks were matched only now: read the volume again and repeat. It also answers
`409` while the server moves, and while the portal cannot tell which disk holds which volume.

`CREATE_SNAPSHOT` allows up to 32 customer snapshots per server. Each counts against `diskGb` at the provisioned
size of the server's disks, as they are now: to add 10 GiB of disk to a server with two snapshots (a larger volume or
flavor, a new volume, or one that is attached) needs 30 GiB of free quota, or 20 GiB for a volume that exists already. So does a
`ROLLBACK_SNAPSHOT` that attaches a volume again that was detached since. While its snapshots
cannot be read, such a change is refused with `503`. When the server or its disks cannot be read after it, also when it failed
halfway, its growth stays held for up to 25 minutes. Each storage must have room for its attached disks again while keeping `storageHeadroomPct`
free. A count, quota or space refusal returns `409`. Platform snapshots do not count. Existing snapshots can still be
listed or deleted above the limit. Proxmox reserves `current` and `pending` (including `Pending`); these names return `400`.

`LIST_SNAPSHOTS` gives a snapshot `"state": "incomplete"` while it is being made or deleted, and when that was cut off
halfway. It is not billed and does not count against `diskGb`, but keeps its name and its place among the 32. `ROLLBACK_SNAPSHOT`
to it answers `409`. `DELETE_SNAPSHOT` removes it once the server has no lock and no task is at work on it, and answers
`409` until then. An open console does not count.

`ROLLBACK_SNAPSHOT` keeps the server's current network cards and addresses. If they cannot be set back, it returns `409`
and the server stays stopped. After a rollback that was interrupted, `START`, `REBOOT` and `REBUILD` set the network back
before anything else, and return `409` while that is not possible. `ATTACH_PUBLIC_NETWORK` keeps the reverse name when it
reconnects an address still allocated to the server. `DETACH_PUBLIC_NETWORK` also frees a public address allocated to the
current server when an earlier rollback left a different address on the card.

**Naming a server, with one Proxmox location or several.** Every Proxmox cluster numbers its VMs from 100, so
one project can have a server 101 in each of its locations. Where a request names a server in `serverId` (a volume
or image create, `ATTACH`, `DETACH`), send the `id` of its row:

- A volume or image create with it runs in that server's location, whatever `x-service-id` or `?serviceId=` says.
- `ATTACH` and `DETACH` run in the volume's location. A server of another location answers `409`
  (`Server db-1 is in another location (Singapore 2). Choose one in Singapore 1`). So does the row id of a network
  or security group of another location, where a server, load balancer, cluster or rule names one.
- `serverId` also takes the VM number as a string (`"101"`). In a project with several Proxmox locations the
  request must then name the location of the server with `x-service-id` or `?serviceId=`, for `ATTACH` and
  `DETACH` the volume's own. Without it the answer is `400`, or `503` while the project's other location cannot be
  read. With one Proxmox location nothing is asked.
- The members of a load balancer are VM numbers of the load balancer's own location. The `imageId` of one of the
  project's own images is a number too: of the location a new server is made in, or of the server that is rebuilt.

**Reading one resource.** `GET /api/v1/project/{id}/cloud/{resourceId}` (the MCP tool
`get_cloud_resource`) attempts to refresh a Proxmox server, bucket, Kubernetes cluster, managed database or
sandbox from its provider. A provider outage normally leaves the cached row available with `200`. An archived
sandbox answers `404`; a vanished Kubernetes cluster or database is archived and answers `404` once its row is
two minutes old. A resource of another project answers `404` before any provider is asked.

For a Proxmox `SECURITY_GROUP`, check `data.securityGroup.rulesReadback` on that individual GET.
`live` means `security_group_rules` came from the named group on this read, including a verified empty list.
`unavailable` means the group or its rules could not be verified. The response keeps the cached rules for display,
not as a baseline for edits. The description is always portal metadata. Lists, `LIST_RULES` and older versions
do not provide this freshness check. This is a configuration read, not evidence that a node has applied a change.

For a `BUCKET`, check `data.objectLockReadback` on that individual GET.
`live` means `data.objectLockEnabled` came from a verified live object-lock read of the project's bucket on this request.
`unavailable` means the object store or object-lock configuration could not be verified. The response keeps any cached
`data.objectLockEnabled` for display, not as proof of current state. Lists, creates, actions and older versions do not
provide this freshness check.

At API level 4, a client with read access can compare these settings without a separate action:

- Read the individual server to get `data.server.networkIds` and `data.server.securityGroupIds`. Lists and action
  responses do not carry these fields. `networkIds` maps NIC slots to configured network IDs, for example
  `{"net0":"private","net1":"public"}`. It includes pending NIC changes, not the NICs still running until reboot.
  `securityGroupIds` lists the project's groups referenced by the VM firewall. Both fields use external IDs, not row
  IDs. An empty map or array means none. `"unavailable"` means the API could not read or verify the value now; read
  the server again before comparing it. The VM's current SMBIOS UUID must match the stored UUID; a matching pending
  SMBIOS edit alone is not enough. If the API cannot verify the VM's identity, both fields are unavailable.
- `data.loadbalancer.flavorId` is the flavor slug for both single appliances and pairs. Older single appliances gain
  the field when the platform next verifies their VM and reads its flavor tag.
- `data.objectLockEnabled` on a bucket is a boolean. The API records it at creation and reads it from the object store
  on a detail refresh. Usage updates keep the last known setting. If it is missing, the setting is unknown, not false.
  Require `data.objectLockReadback: "live"` on the individual GET when you need live verification rather than a cached
  value.
- `data.cluster.allowed_cidrs` lists only the customer's Kubernetes API source ranges, including a provider default
  applied at creation. An empty array means no restriction by source address. `data.cluster.platform_access`
  shows the configured maintenance addresses separately as `{cidrs, reason}`. It is not a live connection check.
  The project's service list includes `platform_access` for the create form. Send only the customer's `data.allowedCidrs`;
  create and action requests naming platform fields or `clientAllowedCidrs` return `400`.
  From v0.20.0 `{"action": "SET_ALLOWED_CIDRS", "data": {"allowedCidrs": ["203.0.113.0/24"]}}` on the cluster replaces the customer's
  list and answers `{"result": "UPDATING"}`. An empty list allows every source address, also where the provider has a
  default; a missing one, or an entry that is empty or not a CIDR, is `400`. It needs the same permission as the other changes of a cluster and touches no quota.
  Include the address the cluster's nodes connect from ([Kubernetes API access](managed-k8s.md#kubernetes-api-access)).
- `{"action": "ROTATE_KUBECONFIG"}` on a cluster issues a new admin kubeconfig and answers `{"result": "ROTATING"}`. It revokes
  nothing: files from before keep working until the certificate in them expires
  ([Downloading the kubeconfig](managed-k8s.md#downloading-the-kubeconfig)).

**Records of a DNS zone.** `GET /api/v1/project/{id}/cloud/{resourceId}/records` (from v0.18.0, the MCP tool
`list_dns_records`) reads them from the DNS server: a list of `name`, `type`, `ttl` and `records`, each with `content`
and `disabled`. The SOA is left out. It needs `project:cloud_resource:read` or `project:cloud_resource:manage`. The
action `LIST_RECORDS` answers the same below `result`, as the MCP tool does, and needs the second, like every action.
`404` for a resource that is no DNS zone, `409` when the server does not hold the zone for this project, `502` when it
does not answer. A project has at most 50 zones: past that `POST /api/v1/project/{id}/dns-ownership` and the create of a
`DNS_ZONE` answer `409`. A set with values that the portal wrote, or relies on, for something else in the project also has
`managed`: a list of `{nameId, owner, values}`, where `owner` is for example `app/<id>`, or `another project` without a
`nameId` for one of another project or of this cloud itself (only in a domain at Cloudflare that several opened). In such a zone a record also has
`proxied: true` when Cloudflare answers for it with addresses of its own, and a `ttl` of `1` is Cloudflare's *Auto*.

**Connecting a domain at Cloudflare** (from v0.18.0). `POST /api/v1/project/{id}/cloud` with
`{"type": "DNS_ZONE", "data": {"name": "example.org", "credentialId": "<id>"}}`, where `credentialId` is a
[DNS token](#dns-tokens-of-a-project) of the project with the `records` level. A certificates-only credential is refused (`400`)
before the portal writes a test record. The domain stays where it is and becomes a zone of the project, with the
same actions as any other. It goes to the project's provider of the kind `dns-hosted` when the request names no service. It needs
`project:cloud_resource:api_access`; editing records afterwards needs `manage`, as always.

- The token proves that the domain is yours: a TXT value is written at `_acme-challenge.<domain>` and removed again. There is no
  ownership challenge. `409` with the reason when the token cannot do that, `400` when `name` is only a part of a domain there,
  `404` for a token of another project, `502` when Cloudflare does not answer, `409` past 50 zones.
- `data.zone` has `backend: "cloudflare"`, `zoneId`, `credentialId`, `nameservers` (Cloudflare's for this domain) and `status`:
  `ACTIVE`, `PENDING` (the domain's name servers are elsewhere, so nobody sees the records yet) or `NO_ACCESS` (the token expired, was
  withdrawn, or does not see the domain any more). The services sync refreshes it, and so does a new token in the place of the old
  one. No answer of Cloudflare removes the zone here.
- The same request with another `credentialId` changes the token of a zone that is connected. A token that a zone is opened with
  cannot be deleted (`409`).
- A project has one connection for each domain: `409` when another provider of this kind has it already.
- Two projects may connect the same domain. A name that one of them holds is a conflict for the other, which is not told whose it is.
- `DELETE /api/v1/project/{id}/cloud/{resourceId}` **disconnects** the zone and needs `api_access` too. The records the portal wrote
  for this project are taken out; the domain and all other records stay. It does not need `manage`, and connecting does not either.
  - `502` while Cloudflare does not answer or gives another error, `503` while the portal cannot read the token, `409` when somebody
    changed one of the portal's records there while the request ran. The zone stays connected. Records that were taken out before the error are written again within the hour, unless you disconnect again first.
  - With a token that Cloudflare refuses, or that does not see the domain, the zone goes from the project and the portal's records stay at
    Cloudflare. The API's log names them.
  - `404` when the zone was disconnected already, also when the domain was connected again since.
- `SET_RECORD` and `DELETE_RECORD` are about everything at the name and type but the portal's own values. A value that somebody added at
  Cloudflare since you read the records, and that is not in your list, is deleted without a message: read them again right before.
- A change of a record is refused (`409`) when somebody changed that name at Cloudflare while the request ran. Nothing was written: try
  again.
- With the service `dns` switched off for the region no domain can be connected (`404`). Those that are connected keep working and can be
  disconnected.
- Names at the site's own zone (`config.siteZone`, [below](cloud-integration.md#domains-at-cloudflare)) are refused (`409`), and so is
  an NS record above it.

**Changing a record of a DNS zone.** The actions `SET_RECORD` and `DELETE_RECORD` replace or delete what the caller has at one
name and type. For `SET_RECORD`, unquoted TXT text is literal, including backslashes. Quote zone-file strings if they
contain escapes that should be decoded. To publish an RFC 7505 null MX, send `0 .` as the only MX value at that name.
A customer edit returns `400` if it grows a set past 100 values (including values kept by the portal), or adds a set
when the zone already has 5,000 sets. Existing zones stay readable, and sets can be deleted or replaced without
growing past either limit.
From v0.18.0 these actions keep what the portal wrote there, and what it found there and relies on:

- TXT, CAA and SRV: the portal's values stay beside the ones sent, and `result.kept` names those that were not in the list. In
  an SPF line of the caller's the portal's senders stay. Deleting a set in which everything is needed by something in the project
  is a `409`. A value of the caller's own that something relies on, and that he leaves out, is in `kept` too: it goes when nothing
  needs it any more, also when a later list has it again. To keep it after that, add it again then.
- A, AAAA, CNAME, MX and PTR, and a TXT text of which there may be one at a name (DMARC, TLS reporting, MTA-STS): `409`, with
  `errors.details` `{owner, nameId}`. Change it at the owner.
- A record that is switched off on the DNS server (`disabled`) stays off when a list with it is saved. Delete the set and add it
  again to switch it on.
- `409` too when the change cannot start within 10 seconds, because another change of the same zone runs or the portal is busy with
  other DNS changes. Nothing was written then. Who changes many records of a zone sends them one after another, or tries again on
  `409`.
- `409` for at most five minutes at a name where the portal has a record and whose last change the site's DNS server did not confirm:
  that change may still arrive and would take the new one back. The message says until when.

**DNS names.** The records the portal writes for the things of a project (from v0.18.0). So far these are the proofs
of certificates in the project's own zones, `owner` `cert/<id>`, each there for the minutes of an order.

- `GET /api/v1/project/{id}/dns-names` (`project:cloud_resource:read`): a list of `id`, `name`, `type`, `owner`, `wanted` (the
  values), `ttl`, `state`, `message`, `checkedAt`, and `title` and `values` (`[{label, value}]`) to show to a person: what to add,
  and what stands there now. `replace`, when there is one, are the values that somebody can agree to replace. `state` is
  `READY`, `WAITING` (the domain is served elsewhere: add the record there, the portal looks for it), `CONFLICT` (something else
  stands there, and was not touched) or `ERROR` (the DNS server did not answer; tried again every minute). `replaced` is what
  stood there before, when somebody agreed to replace it.
- `POST .../dns-names/{nameId}/put-back` (`project:cloud_resource:manage`) writes `replaced` again and takes the portal's record
  away, with every other record of the same `owner` at that name that cannot stand beside what comes back: when a CNAME comes back,
  an A, an AAAA and a TXT record. `409`, and nothing is changed, when nothing was replaced, when the record is not the portal's any
  more, or when a record of somebody else is in the way, which the message names. An IPv4 and an IPv6 address that replaced one
  CNAME are put back together, at the record that has `replaced`.
- `POST /api/v1/project/{id}/dns-lookup` with `{"name": "shop.example.org"}` (`project:cloud_resource:read`) says who serves a
  name in public: `{name, zone, nameServers, provider, signed, alias, addresses, pointer, here}`. `provider` is `cloudflare` or
  absent, `signed` says that the registry has a DS record, `here` is the zone of this project that holds the name. The answer is
  what the public DNS says: the public resolvers are asked (`1.1.1.1`, `8.8.8.8`), whatever the `ownershipResolvers` of the DNS
  provider are. A name that only the operator's network knows has no `addresses`, and `zone` is the public domain above it, when
  there is one. `502` when no resolver answers, `429` past 20 a minute for a project, over all API replicas.

<a id="reverse-names"></a>

**Reverse names.** A reverse name is the PTR record of a public IPv4 address. Networks offer it only after the operator switches it on.
Requires API level 13 on every replica. Project tokens can list at `read`, `manage` or `full`; setting and removing require
`manage` or `full`. A token cannot use these routes in a project other than its own.

- `GET /api/v1/project/{id}/public-addresses` (`project:cloud_resource:read`): the public addresses of the project, each
  `{serviceId, networkId, ip, resource: {id, kind, name}, reverse}`. If the address is retained after its server disappears,
  `resource.id` is empty and `resource.name` is omitted. `reverse.offered` says whether the address takes a name, `name`
  is the desired name. `current` is a different name last seen in public DNS, `warning` can identify a prior holder's name,
  `kept` identifies a PTR preserved from provider inventory, and `forwardOk` reports the result of the last forward check once
  one has matched. The list omits other projects' addresses and makes no DNS queries; `checkedAt` is the last check time.
- `PUT .../public-addresses/{serviceId}/{ip}/reverse` with `{"name": "mail.example.org"}` (`project:cloud_resource:manage`) sets the
  name and answers the address. The same name again looks at once. `400` for what is no host name, `404` for an address that is not the
  project's, or is no more when the name is stored, `409` when the network takes no reverse names or the project is suspended or being
  deleted, `429` after 20 changes in a minute.
- `DELETE` of the same path (`project:cloud_resource:manage`) starts removal and returns the address. It works with the switch
  off or the project suspended. Both mutations return `404` on an unknown or foreign address and `503` if the service is unavailable.

| `reverse.state` | Meaning |
| --- | --- |
| empty | No pending change or desired name. |
| `CHECKING` | The portal is checking DNS or waiting for prior removal before writing a new name. |
| `WAITING_FORWARD` | The A record does not yet point at this address. `todo` describes what to add. |
| `ASKED` | The operator must send a request to the address provider. Also when public DNS finds this address at the provider while the rest of its block is in the portal's zone. |
| `WRITTEN` | The portal wrote the PTR into its own reverse zone, but has not confirmed it in public DNS. Also while a name server of the zone has not taken over the change yet, or public resolvers do not agree. |
| `ACTIVE` | Public DNS confirmed the desired name. |
| `REMOVING` | The portal is checking that the old name is gone. |
| `FAILED` | The change failed or the portal found a conflicting record. Read `message`; an unexpected PTR is not overwritten. |

**Deleting a resource of one type (`?type=`).**
`DELETE /api/v1/project/{id}/cloud/{resourceId}` deletes whatever resource the id
names. With the optional query parameter `type` (a resource type, such as `SERVER`
or `DNS_ZONE`) it deletes only a row of that type: a row of another type answers
`409` (`This resource is a DATABASE_CLUSTER, not a SERVER. Nothing was deleted`)
before anything is deleted. A `type` that is empty or not a type name in capitals
answers `400`. Without the parameter the route is unchanged.

The `FLOATING_IP` row of a load balancer pair is deleted with its load balancer, and
answers `409` on its own. Only when the portal has no such load balancer any more, as
after a restore of an older database, does the delete give the address back, and it
answers `409` until the servers of the pair are deleted.

**Outbound filter of a server (`egressPolicy`).** A server is `allow` (outbound
traffic open, what every server is unless set otherwise) or `deny`: only what
the outbound rules of its security groups name leaves it, plus DNS.

- The server action `SET_EGRESS_POLICY`, data `egressPolicy`: `allow` or `deny`
  (anything else is a `400`). A server create takes the same key (absent =
  `allow`). The answer is the server's row.
- `deny` writes, in this order: a record of what was asked (who, when, the VM's
  uuid), the platform's DNS rules on the VM (comment `proxcloud:egress`), then
  the VM firewall's `policy_out DROP`, with the firewall on and every NIC
  filtered. A step that fails answers an error and keeps the record, and the next
  sync finishes the tighter state. `allow` writes `policy_out ACCEPT` first (a
  failure changes nothing), then removes the record and the platform's rules.
- DNS: the platform opens UDP and TCP 53 to the resolver the server was given,
  and nothing else: the vnet's gateway on a network with DHCP, the server's own
  cloud-init `nameserver` (including a provider fallback stored at create) or
  else the node's DNS on a network without DHCP.
  Port 53 to any other address stays closed. **DNS answers every name**, so data
  can still leave a filtered server inside DNS lookups: the switch is not proof
  against that. IPv4 only: no IPv6 leaves a server the platform makes.
- `409`: `deny` while the site's firewall is not enforcing
  (`firewallEnforced.ok: false` on the service); either value on a worker node
  of a Kubernetes cluster, on a load balancer's server or on a
  [gateway server](#networks-with-your-own-gateway-server). Opening any other server
  is never refused.
- Server rows carry `server.egressPolicy` (`allow` or `deny`, what was asked)
  and, on a `deny` server, `server.egressEnforced`: `false` when the last check
  found the server not filtered. The provider sync checks every `deny` server on
  each pass (firewall on, `policy_out DROP`, every NIC filtered, the DNS rule
  against the resolver it has now), and one that does not read so (a hand edit
  in Proxmox) is written back in the same pass and shows `egressEnforced: false`
  until the next pass reads it filtered. A snapshot rollback does not change the
  filter (a snapshot holds the VM's config, not its firewall file).
  `RESTORE_BACKUP` does not either: the backup holds the firewall file of its
  time, and the restore sets the policy the server had before it again, `allow`
  or `deny`, before the server starts. When that fails the server stays stopped
  and the answer is a `409` that names the outbound filter: send
  `SET_EGRESS_POLICY`, then start the server. A server set to `allow` is never
  read or written by the check. The check is skipped for a project whose server
  inventory is not trusted in that pass, which is the case while one of its
  servers has a start-up CD write without a known end
  ([server-seed-safety.md](server-seed-safety.md#operator-status-and-recovery)):
  its filtered servers are then neither read nor repaired, and keep the
  `egressEnforced` of their last check.
- A flip is an audit row `SERVER_EGRESS_POLICY` (verb `deny` or `allow`); the
  sync's repair is `SERVER_EGRESS_NOT_ENFORCED`, a rewritten DNS rule
  `SERVER_EGRESS_DNS_RULE_REWRITTEN`.

Load balancer readiness: `POST /api/v1/project/{id}/cloud/action` with
`{"action":"LIST_LOAD_BALANCER_WARNINGS"}` on a Proxmox service answers
`result`: a list of sentences, one for each thing the site lacks for a load
balancer and only the operator can change: no public network available to the
project, no public address left in the project's quota (`floatingIps`), the
appliance image (`config.lbImage`, default `debian-13`) not in the image
catalog. An empty list means the create is not refused for one of these. A
catalog that cannot be read is not reported as a missing image. The console
shows the list on the load balancers page and disables Create while it is not
empty. `LIST_SHARE_WARNINGS` on a TrueNAS service is the same question for file
shares; the console shows its answer on the file shares page and in the create
dialog, and leaves Create enabled.

Load balancers on a Proxmox service (`type: LOAD_BALANCER`; [cloud-integration.md](cloud-integration.md#load-balancers-haproxy-appliance)):

- **Create** `POST /api/v1/project/{id}/cloud`, data `name`, `networkId`, `publicNetworkId`, `flavorId`, `ha`
  (boolean, **default true**: two appliances sharing the address; `false`: one VM, as before v0.11.0). With `ha`
  the public network must not be an SDN vnet (`400`). The request checks quota for the chosen flavor, one or two
  appliances, and one public address. An accepted request returns `202 Accepted` with a `BUILD` row.
  Poll that row by ID for progress; `data.loadbalancer.jobId` is present while the create job owns appliance
  attachment. A build refusal appears in `data.loadbalancer.statusMessage`. Keep the same `Idempotency-Key`
  when retrying a request whose response was lost.
- **Row** `data.loadbalancer`: as before, plus for a pair `ha: true`, `vips` (its public addresses; `publicIp` is
  the first), `appliances` (each `serverId`, `node`, `privateIp`, `role` as keepalived last said it, `holdsVip`,
  `state`: `up`, `down`, `building` or `gone`, and `reason` when not up) and `replacing` (when a replace started,
  absent when none runs). `status` is `BUILD`, `ACTIVE`, `DEGRADED` (one appliance answers, or both hold the
  address; `statusMessage` says which), `DOWN` or `ERROR`. `left` is the VM of a failed build that could not be
  removed; a delete of the balancer answers `409` until the platform can see that VM or knows that it is gone.
  `unsettledSince` is when the platform last got something to bring a tenant's balancer. It goes when `converged` becomes
  true and nothing is left to look at again; to wait for a change, use `converged`.
- **Waiting for an update:** compare the desired listeners and pools with the current row and require
  `data.loadbalancer.converged: true`. This boolean records the last complete apply of a tenant-managed balancer,
  not live backend health. A configuration save clears it. A single appliance must take or serve the current
  configuration; a pair must have both appliances up and current, one holder, no outstanding change and matching
  HAProxy, keepalived and UDP configuration. A keepalived update that is pending on an appliance is shown in
  `statusMessage` and does not hold back `converged`: the platform restarts a standby by itself, and the appliance
  that holds the address takes the update after the address has moved. `ACTIVE` alone can mean that the old
  configuration still serves. Missing `converged` on an older row is unknown. Cluster-managed balancers use their own per-Service readiness.
- **`UPDATE_CONFIG`** takes `listeners` and `pools`, whole: what the body leaves out is removed. Both kinds of
  balancer take every field below; a field left out or `0` is the balancer's own value, and a body from before
  v0.11.1 (the protocol on the pool only) is read as it was. In the replacement lists, `""` is the same as omitting
  a listener's `protocol`, a pool's `protocol` or `algorithm` (default `roundrobin`), or `healthCheck.type`
  (default `udp-connect` for UDP pools, `tcp` otherwise). Do not substitute empty strings in `expected`.
  At API level 6, optionally send `data.expected` with **both** `listeners` and `pools` copied from the
  resource row's `data.loadbalancer`, including list order and nested fields. Use `null` when the row says
  `null`. The replacement still goes in `data.listeners` and `data.pools`. An invalid baseline, including
  a missing list or an unknown field, returns `400`. A mismatch with the stored
  configuration under the balancer lock returns `409` without saving or applying the change. Read again
  and review the new plan; do not retry the stale edit. This compares configuration, not whether each
  appliance is serving it. Omit `expected` for an unconditional replacement, which is possible only while neither
  the saved nor the new configuration has HTTP rules or a cookie session. With one on either side, also when the
  change removes the last of them, a body without `expected` answers `409`.
  - A **listener**: `port`; `protocol`, what clients are spoken to in, `tcp`, `tls`, `http`, `https` or `udp`
    (absent: its pool's); `certificates`, for `tls` and `https` (below); `pool`;
    `sourceRanges`, IPv4 networks or addresses, at most 512 characters together (`400` past that), absent or empty
    for any address; `connectionLimit`, 1 to 20000 connections open at a time (absent: no limit of its own; 20000
    is what the load balancer holds in all); `timeoutClientData`, milliseconds a client's connection may stay idle,
    1000 to 86400000 (absent: 60 s); `rules`, for `http` and `https`
    ([HTTP rules](#http-rules-and-cookie-sessions-on-a-load-balancer)). One port holds one listener.
  - A **pool**: `name`; `protocol`, what its servers are spoken to in, `tcp`, `http` or `udp` (absent: what its first
    listener needs, `http` when none says); `algorithm` `roundrobin`, `leastconn` or `source`; `members`
    (`serverId`, `port`, `weight` 1 to 256); `healthCheck`; `proxyProtocol` (boolean) with `proxyVersion` `1` or
    `2` (absent: 2), the PROXY header sent to the servers (a health check on the server's own port carries the
    header too; one with `healthCheck.port` carries none, the same port number included, so that port must answer
    a plain connection); `sessionPersistence` `{type: "source_ip", timeout}`,
    which keeps a client address on the server it first reached until `timeout` seconds pass without a new
    connection from it (1 to 86400, absent: 10800), or `{type: "cookie", timeout}`
    ([HTTP rules](#http-rules-and-cookie-sessions-on-a-load-balancer)); `timeoutMemberConnect` and `timeoutMemberData`, milliseconds
    a server may take to accept a connection (absent: 2 s) and a connection to it may stay idle (absent: 60 s),
    1000 to 86400000 each.
  - A **health check**: `type` `tcp` (a connection; also what an absent `healthCheck` means), `http` or `https`
    (a `GET` of `path`, healthy on any 2xx or 3xx; `https` speaks TLS and verifies no certificate), `tls-hello`
    (a TLS hello: healthy when the server answers with TLS, down when it answers in clear) or `none` (no check:
    every server always gets traffic, and `GET_HEALTH` reads `no check`; it takes no other field); `port` 1 to
    65535 or absent for the member's port; `path` for `http` and `https`, starting with `/` and with no space;
    `interval` and `timeout` in seconds, 1 to 300 (absent: every 3 s, connection and answer due within the
    interval); `rise` and `fall`, 1 to 10 checks (absent: 2 and 2). `timeout` is the time the answer may take once
    the check is connected: with it set, the connection must come within `timeoutMemberConnect` (2 s when absent)
    or the interval, whichever is shorter, so on a `tcp` check, which waits for no answer, it only shortens that
    wait.
  - **The protocol of a listener decides the protocol of its pool**: a `tcp` listener needs a `tcp` pool, an `http`
    listener an `http` pool, a `udp` listener a `udp` pool (`400` otherwise, naming both), so a pool serves
    listeners of one protocol. One port holds one listener of each transport: a `tcp` (or `http`) listener and a
    `udp` listener may share a port number. A `tls` listener needs a `tcp` pool and an `https` listener an `http`
    pool: both end TLS on the load balancer and speak plain to the servers. `sctp` and any other value are a `400`.
  - **TLS** (`protocol: "tls"` or `"https"`, on one VM and on a pair). `certificates` is a list of 1 to 10 ids of
    the project's certificates (below); a `tls` or `https` listener without one, any other listener with one, an
    id twice and an id that is not a certificate of this project are a `400`. A client gets the certificate whose
    names hold the server name it asks for (SNI), and the **first** one when none does or it asks for none. The
    policy is fixed: TLS 1.2 and 1.3, suites with forward secrecy and an AEAD cipher only (ECDHE with AES-GCM or
    ChaCha20-Poly1305; no RSA key exchange, no CBC, no DHE). An `https` listener offers HTTP/2 and HTTP/1.1 (ALPN),
    speaks HTTP/1.1 to the servers, adds the client's address to `X-Forwarded-For` and sets
    `X-Forwarded-Proto: https` (replacing what the client sent). `X-Forwarded-For` is **appended**, on an `http`
    listener too: the last value is the one the balancer wrote; earlier values come from the client and prove
    nothing. A server reads the last value only; the PROXY protocol (`proxyProtocol` on the pool) is the way to
    get an address a client cannot forge. A `tls` listener passes the bytes on as TCP; the client's address
    reaches the servers with `proxyProtocol`. TLS to the servers is not offered. The row's listeners also carry `certFiles`,
    which the platform sets and a request cannot. `503` when the portal has no encryption key (below).
  - **UDP** (`protocol: "udp"` on a listener and its pool) is served by a load balancer on two appliances only:
    on one VM it answers `400` "UDP needs a high-availability load balancer". The servers see the address of the
    appliance, not the client's; a UDP pool takes no `proxyProtocol` and no member timeouts, a UDP listener no
    `timeoutClientData`, and its `connectionLimit` counts **per server**. `algorithm` and `sessionPersistence`
    work as for TCP. Its `healthCheck` is `udp-connect` (also what an absent one means), `tcp`, `http` or `none`,
    with `port`, `path` (http), `interval`, `timeout` and `fall` (absent: every 5 s, 5 s, 3 checks; `fall` is 2 to 10, and `rise`
    is refused: a server is back at its first good check). `udp-connect` sends a datagram to the port and pings the
    server: a server that is down leaves in about 10 s, one that runs with the port closed is seen only by the
    ICMP error it sends, which a server under traffic rate-limits. It takes `payload` (the datagram as 2 to 256
    hexadecimal digits; random bytes when absent) and `requireReply` (boolean: up only while the server answers
    the datagram). A UDP listener whose servers are all down answers ICMP port unreachable. A datagram for a UDP port
    without a listener, or for a listener whose pool has no server at all, is dropped without an answer.
- **Certificates** of a project, for its `tls` and `https` listeners (`project:cloud_resource:read` to read,
  `project:cloud_resource:manage` to change):
  - `GET /api/v1/project/{id}/certificates` and `GET .../certificates/{certId}`: `id`, `name`, `subject`, `issuer`,
    `dnsNames` (the subject alternative names, IP addresses among them), `notBefore`, `notAfter`, `fingerprint`
    (SHA-256 of the server's certificate, hexadecimal), `keyType` (`RSA 2048`, `ECDSA P-256`), `chainLength`,
    `file` (the name of its file on an appliance: the SHA-256 of the chain), `createdAt`, `usedBy` (the names of
    the load balancers with a listener that names it), `source` (`upload` or `acme`, below), `names`, `status`, `generation` (1
    after the upload, one more with each new content, 0 while there is none), `updatedAt` (of the last new content) and
    `places`. **No route returns the private key.** Certificates managed for custom function domains are not listed or
    accessible by ID and cannot be selected for another place. Check their status under Functions.
  - `places` says for each place that uses it what was **seen** there: `kind` (`load-balancer`, or `app` for a role of an app;
    `usedBy` names both), `ref` (the id of its cloud resource, for an app `<app id>/<role>`), `name`, `state` and `reason`. `CURRENT`: every appliance is up and was seen to serve the
    configuration with the certificate as it is now, since its last new content. `PARTIAL`: some of them were; `reason`
    says how many, and whether the one that holds the address is behind. `UPDATING`: a change of the last minutes is on
    its way. `BEHIND`: no appliance was seen so, with the reason; also in a project that is not active, whatever was seen
    before. `WAITING`: the certificate has no content yet, or, for a place that is no load balancer, none that is valid
    for the names it is served under; or the portal was away and asks the authority first, which `reason` then says. For a load balancer, it is the whole configuration that is compared: another change
    of the load balancer that waits there gives `PARTIAL` or `BEHIND` too, and `reason` says what it is.
  - `POST /api/v1/project/{id}/certificates` with `name` (as a load balancer's), `certificate` (PEM: the server's
    certificate first, then each intermediate that signed the one before it; at most 5) and `privateKey` (PEM,
    PKCS #8, PKCS #1 or SEC 1, **without a passphrase**). Checked: the key belongs to the first certificate; the
    chain is in order; no certificate of it is signed over SHA-1, MD5, MD2 or RIPEMD-160, unless it signed itself (a root); RSA
    of 2048 to 8192 bits or ECDSA on P-256 or P-384; 16 KiB at most together. `400` with the reason otherwise,
    `409` for a name the project has, past 50 certificates (the one of each custom domain of a function counts too), or in a project that is suspended or being deleted. An expired certificate, one not valid yet and one
    that names no host are taken, and the answer carries `warnings`. The answer is the certificate as `GET` gives
    it.
  - **Certificates the portal gets and renews**, where the site offers an authority (`authorities` in `certificate-options`
    below; [how an operator turns it on](configuration.md#certificates-the-portal-gets)). Anywhere else these calls are a `409`.
    - `POST .../certificates` with `{name, acme: {names, authority, keyType}}` in place of a chain and a key. `names`: 1 to 20
      domain names, wildcards too; `authority`: the first one offered when absent; `keyType`: `ecdsa-p256` (default) or `rsa-2048`.
      Without `name` it gets one from its first domain. The answer comes at once, `status` `ISSUING`; the row is there from then
      on, and a listener may name it. `409` for names the portal already gets a certificate for from that authority, with whatever key: the authority counts by the names.
    - `PUT .../certificates/{certId}` with `{acme: {...}}`: other names, or, on an upload, **let the portal renew this**. What
      is left out stays (an upload: its names, the first authority, `ecdsa-p256`), but for an authority that is offered no more: the
      first one takes its place. No listener is edited: what is in service stays until the new content is there, and a
      try that fails changes nothing. A name that would be lost is the `409` described below, before anything is ordered. A
      chain and a key on such a certificate make it an upload again. A certificate that was made for an app is changed there: `409`.
    - `POST .../certificates/{certId}/renew` with `{}`: now, with a new key, or another try at once of an order that failed.
      Three times in 7 days, then `429`. One that waits for its DNS or a limit only looks again, which does not count.
    - `POST .../certificates/{certId}/renew` with `{revokeOld: true}` or `{revokeNow: true}`, for a key that somebody else may have: a
      new certificate with a new key, and the authority revokes the old one ([how that goes](certificates.md#revoke)). With `revokeOld` it
      waits until the new one was seen in every place, 24 hours at most; after that the old one is revoked whatever still serves it.
      With `revokeNow` it does not wait: what still serves the old one breaks for clients that check. `generation` (default: the one
      of now) says up to which content: everything the portal got for the certificate until then and that has not ended is revoked. Send
      the one that was shown: when it has a successor already, no other certificate is ordered, so a request that comes twice does no harm.
      With `revokeNow`, the `generation` of a revocation that waits ends the wait. The limit of three renewals does not hold it back, and it counts as one.
      `409` for an uploaded certificate, which its issuer revokes, for one without content, for one that is revoked or has ended, and
      where the site offers its authority no more, and in a suspended project. No deletion takes a revocation back, neither of the certificate nor of the project.
    - `revocation` in the answer, until the revoked certificate would have ended: `state` (`WAITING`; `REVOKING`: the authority is asked until
      it has done it, `message` and `nextTryAt` say why it has not yet; `REVOKED`), `generation` (the content it is of: an open one is
      answered before one that is done, and of two the newer), `askedAt`, `revokeAt` (at the latest), `revokedAt` and `waitsFor`: places as in `places`, and one of the `kind`
      `certificate` while the new one is not there. A place counts only when it is `CURRENT`.
    - `revoked`: `true` while the certificate in use is revoked itself and no new one is there, whatever `revocation` speaks of.
    - `mayServe`, of a certificate the portal got: places as in `places` that do not name it, and were not seen with what they are to serve now. They
      may still serve a certificate they named before, so a revocation waits for them too.
    - A certificate that is known to be revoked goes into service nowhere any more, as one that has ended: a load balancer whose
      listener names it takes no change until the new one is there. Its `status` and `appliances` say how its VMs are meanwhile
      (`ACTIVE` while they serve what they have), and its `statusMessage` names the certificate.
    - `POST .../certificates/check` with `{names, authority, keyType}`: a list of items, one for each domain that has to be proved
      and one for a limit that would hold the order back now. It changes nothing. `429` past 20 a minute for a project, over all API replicas
      and beside the count of `dns-lookup`. The console asks every ten seconds while a form is open and something is left to do.
    - An **item** is `id`, `kind` (`dns`, `cname`, `dns-credential`, `dns-token`, `certificate`), `title`, `message`, `values` (`{label, value}`, a
      record to copy), `state` (`READY`, `WAITING` for something, or `CONFLICT`: no waiting helps, take the name out) and `required` (`false`:
      nothing waits for it). `dns-token`: the order will use a DNS token of the project. Unless the last write check proved this exact
      TXT name, the item is `WAITING` with `required: false` and the order can still try. Where the site has a site zone, `values` is
      the optional CNAME record that would do it without the token, even when `state` is `READY`.
    - **A name is proved** in the first of these ways that is open. All of them are looked at again before each order, renewals too:
      1. A CNAME record at `_acme-challenge.<name>` that leads to the target in `values`. The target is the same at every call, and only for
         this project and this name. A record that leads anywhere else is named in `message` and not followed.
      2. A DNS zone of the project that holds the name, on the site's DNS server or connected at Cloudflare. Other TXT values at the name stay.
         The domain has to use the name servers of that zone. When the public DNS shows others, the zone is no way: the item is `WAITING` with
         the name servers to set, and no order begins. When no resolver answers, the zone counts as used. A connected zone whose token may
         only read is `WAITING` too: before an order starts the portal proves again that the token may write, unless it did within the last five
         minutes. A right that goes in those minutes shows at the write that is refused: that try fails, and none starts after it. Another
         token of the project that reaches the domain takes its place.
      3. The name that the site gave to a server or a load balancer of the project (`config.siteZone`): for exactly this name, and for no
         wildcard below it. Any other name below that ending is a `400` in an order, in the same words whether somebody has it or not.
      4. A DNS token of the project (below) that reaches the domain, even if the site also hosts a zone for the name.
         When a token from a provider other than Cloudflare covers the name, the portal uses a token only if exactly one
         provider matches the name servers in public DNS.

      With none of them the item is `cname`, with the record to add, or `dns-credential`: it asks for a token. That is so on a site without a
      site zone, and where the provider refused the token that reached the domain; in the second case `values` has the CNAME record too.
      A zone or a name of another project is answered as one that nobody has.
    - `GET` then also has `acme` (what was asked for), `reason`, `nextTryAt` (an estimate where a limit is the reason), `renewAt`,
      `items` that are still to be done, and `status`: `ISSUING`; `WAITING` for a limit or for somebody; `ACTIVE`; `RENEW_FAILED`: the
      content of before is in service; `ACTION_NEEDED`: a first try failed, or the site no longer offers the authority.
      A failed try is repeated after 1, 2, 4, 8, 16 and then every 24 hours; one that waits for its DNS looks every five
      minutes, and at once when a token is stored or checked, at a `renew`, and when a `GET` finds that what it waited for is done. For that a
      `GET` uses what the public DNS said within the last 20 seconds, and asks again after them. A way
      that was closed before a renewal, such as a zone that was deleted, makes the renewal `WAITING` with the reason: nothing is ordered,
      and the certificate of before stays in service.
    - `public`, of a certificate with content the portal got: `false` when that content is of an authority no client trusts. `acme` may
      ask for another authority by then; `public` changes when the new content is there.
    - `alarms` (`{message, mail}`), of an upload too: it is about to end (30, 14, 7 and 1 days before, one the portal renews 7, 3 and
      1), its renewal has not come through for three days, a place is behind for a day. Every owner of the project gets one mail
      about each. `mail`: `sent` when all have it, `failed` or `skipped` (the site sends none), absent while one is still to go out.
    - A project gets 20 orders a day, and one domain 40 new certificates in 7 days for all projects together. More wait, with a date.
      A suspended project's certificates are renewed, and its load balancers get them when it is active again.
    - After the portal was away for more than an hour, or with a restored database that is older than that, a load balancer that uses such a certificate
      takes no change until the authority was asked about it, a minute or two; its status says so. A change that was saved
      meanwhile arrives with the next pass, up to five minutes later. It takes longer when the authority wants the certificate
      replaced at once, as one that it revoked: until the new one is there, whatever that waits for. No place reads `CURRENT`
      before it was looked at again. A restored copy that is younger than an hour is not told from a restart: what the places say is of
      the copy then, and one renewed after it may go back to the certificate of before, which has not ended yet. One that has ended is
      put into service nowhere, and a load balancer whose listener names it takes no change until it is renewed or taken off.
  - `DELETE .../certificates/{certId}`: `409` naming the load balancer while a listener names it, or another place that
    uses it. A revocation that was asked for goes on.
  - `PUT .../certificates/{certId}` with `certificate` and `privateKey`: new content under the same id. No listener is
    edited: each load balancer that names the certificate gets it in the background, in one reload per appliance that
    closes no open connection, the standby first; `places` says how far it is. Checked as an upload is, and more
    strictly: an expired certificate, one not valid yet and a certificate authority's own are a `400`. A name the
    certificate had and the new one has not is a `409` with `errors.details.lostNames` and `errors.details.generation`,
    until the request says `acceptLostNames: true` and that `generation`: when the certificate got other content
    meanwhile, the `409` comes again with the names of now. A wildcard covers the names below it. `409` too in a suspended
    project. A push that an appliance cannot take, a reload that fails and an appliance that had to be started are tried
    again for two minutes, and after that about every five minutes by a [maintenance job](jobs-scheduling.md#maintenance-jobs),
    unless the operator turned those off, until each appliance was seen with it. The same content again changes nothing on the certificate (`generation` stays)
    and asks its load balancers at once: one that is not `CURRENT` is tried for another two minutes. A saved change of the load balancer (`UPDATE_CONFIG`) does the same.
  - A listener may name a certificate that is still being issued: it is left out until it has content, the other
    listeners are served, and `GET_HEALTH` lists a listener with no other certificate as `waitingForCertificate`.
    `UPDATE_CONFIG` answers `409` when such a certificate would take the place of one that is served, come before the
    listener's first certificate that is served (its default), or turn a listener without TLS into one with it.
  - The chain and the key are stored as one blob encrypted with the portal's encryption key (AES-256-GCM, bound to
    the project and the certificate id). `POST` answers `503` on a portal whose encryption key is missing or
    shorter than 32 characters, and nothing is stored. A project's certificates are deleted with the project.
- <a id="dns-tokens-of-a-project"></a>**DNS credentials** of a project. Reading needs `project:cloud_resource:read`.
  Storing, changing, checking and deleting one needs `project:cloud_resource:api_access`, not `manage`.
  **No route returns credential values.** See [DNS providers](dns-providers.md) for permissions and supported uses.
  - `GET /api/v1/project/{id}/certificate-options` returns `providers` and, if the site can get certificates,
    `authorities` (`id`, `name`, `public`). Each provider has `id`, `name`, `levels` (`certificates` for TXT proofs,
    `records` to connect a zone), `zones` (`list` or `named`), `writes`, `reach`, `proof`, `guide` (a link within the
    provider guide), `wait`, `poll` and `ttl` in seconds, and `fields` describing the form. `ttl: 0` means the domain
    supplies the TTL for a new TXT record set. Each field has `name`,
    `label`, `help`, `secret`, `optional`, `kind` (`line`, `text` or `choice`) and, where applicable, `choices`,
    `max` (bytes) and `pattern`. Where available, `clusterAnnotation` is `proxcloud.io/lb-certificate` and
    `clustersToUpdate` lists this project's cluster ids still on protocol 1. Those controllers do not forward the annotation.
  - `GET /api/v1/project/{id}/dns-credentials`: a list of `id`, `name`, `provider`, `levels`, `createdAt`, `checkedAt`,
    `problem` (a refused credential is not used until replaced or checked again), `pending`, `leftover` (below) and
    `zones`. Each domain the key **sees** has `name`, `zoneId`, `nameServers`, `active` (the provider serves it) and
    `editable` with `checkedAt`. When known, `provedFor` names the last TXT record where writing and removal succeeded.
    This check does not prove permission to edit the whole zone.
  - `POST .../dns-credentials` with `name` (lowercase letters, digits, dashes, at most 32), `provider` and `fields`,
    an object of text values keyed by field name. For example, `{"name":"main","provider":"cloudflare","fields":{"token":"<API token>"}}`.
    Saving reads all visible domains (`list`) or the one zone specified in the fields (`named`). It writes no test record.
    `400` for missing, unknown or invalid fields, a refused key or no domain; `409` for a name already taken, past 10
    credentials or in a suspended project; `502` for a failed read; `503` without a portal encryption key.
    For Cloudflare use *Zone Read* and *DNS Edit* on one domain. The Global API Key is refused.
    For [DigitalOcean](dns-providers.md#digitalocean) use `provider: "digitalocean"` and put a personal access token in
    `fields.token`. The portal uses it for certificates only. The `domain:read` and `domain:update` scopes let the token
    change DNS records on every domain in the team. Use the CNAME instead if offered. Tested against a fake API only.
    For [deSEC](dns-providers.md#desec) use `provider: "desec"` and put an API token in `fields.token`. It is for
    certificates only and has been tested against a fake API only. Limit the token to TXT writes at each exact challenge name.
  - `PUT .../dns-credentials/{credId}` with `name`, `fields` or both. A rename alone keeps the key. Send the full set
    of fields to replace it. This repeats the read and clears old write checks. The provider cannot change.
    Both POST and PUT still take a top-level `token` instead of `fields` for Cloudflare. Sending both is a `400`.
    While v0.18 portals still run, send `token` for Cloudflare and wait to add other providers. Older portals ignore `fields`.
    The request body limit is 8 KiB.
  - `POST .../dns-credentials/{credId}/check`: reads the domains again. With `{"name": "shop.example.org"}` (or
    `*.example.org`) it also writes a random TXT value at `_acme-challenge.<name>` and removes it; other values at that
    name stay. The answer is the token as in the list, with `check`: `{ok, zone, record, message}`. `ok` is `true` only
    when the value was written **and** removed. A token that may not is a `200` with `ok: false`, and so is a value that
    was written and is not removed yet (then it is in `pending`, and an outage leaves `editable` as it was). `409` while
    another check or change of the same token runs. `502` when the DNS provider does not answer; when that was the write itself,
    the message says that it is not known whether the value was written, and it is in `pending`.
  - `DELETE .../dns-credentials/{credId}` answers `409` while a connected zone is opened with the token (for the site: while a
    provider's `siteZone` is). Otherwise it tries to remove what is pending and answers as `leftover` what may be left. `409` while a
    certificate is renewed with the token and neither another token nor another way proves its domain. A replacement deSEC token must
    pass a write check for the exact challenge name. The portal remembers the last 64 names proved per deSEC token and forgets a name
    if deSEC refuses its TXT write. The message names the CNAME record that would work, where the site has a site zone.
  - `pending` names test records (`name`, `value`) the portal wrote, or may have written, and still tries to remove: a
    [maintenance job](jobs-scheduling.md#maintenance-jobs) does so every minute. A write whose answer was lost is looked
    for during five minutes. After five refusals, for example of a withdrawn token, the record moves to `leftover`. Such a
    record does no harm; delete only that TXT value at your DNS provider.
  - The portal encrypts credentials and binds them to the project and the row. Cloudflare keeps its original token format.
    For other providers the encrypted fields are also bound to the provider. Deleting a project removes its credentials
    after cleaning up `pending` records. Cleanup waits at most a day and logs any records left behind.
  - The MCP tools `list_dns_providers` and `list_dns_credentials` use the two GET routes with `?view=summary`.
    They list provider capabilities and project credential ids, names, providers, levels and domains. Neither accepts a key.
  - The site has credentials of its own on the same routes below `/api/v1/admin` (`admin:service:manage`). Only providers
    with the `records` level can open the site zone. No project sees the site's credentials.
- **`REPLACE_APPLIANCES`** (a pair only; `409` on a single VM, while it is still being created, or while a replace
  runs): answers the row with `replacing` set and rebuilds the appliances one at a time: one that is not up first, the
  one that holds the address last, and only while the other one is up to take the address. A delete answers `409` while
  it runs, and works at once when the portal stopped in the middle of it. Refused while the project is suspended, like any change, and refused with the reason, before anything is
  destroyed, when a new appliance could not be built: the flavor is not active, or the image or the public network is
  not available. Also `409`, with nothing changed, while the platform cannot see the VM of an appliance and its number is
  still in use ([vm-inventory-safety.md](vm-inventory-safety.md#a-vm-the-portal-cannot-see)). An appliance whose host is
  down or does not answer is not replaced, because it may still run there: the replace stops with that in `replaceFault`. While the
  host is down, a delete answers `409` and destroys nothing. `replacing` goes when the replace ends, or at the next check of the load balancer after the portal
  stopped in the middle of it. `replaceFault` then says why a replace stopped early, until the next one starts.
- **`GET_HEALTH`** answers `result` (each member's state as HAProxy sees it, and for a UDP pool as the kernel's
  IPVS table holds it: `UP` in the table, `DOWN` taken out by its check; for a pair, the appliance holding the
  address) and, for a pair, `appliances` as just read. A member the stored configuration holds and the running
  HAProxy does not has `status` `NOT LOADED`; the answer then also has `notLoaded` (the listeners HAProxy does not
  run, each as `port` or `address:port`) and `message`; a listener that waits for its certificate is in
  `waitingForCertificate` instead. A member whose server left has `status` `""`. Like every action it needs
  `project:cloud_resource:manage`.

Project invitations (`/api/v1/project-invites`, customer realm):

| Call | Who | Answer |
|---|---|---|
| `POST /invite` `{email, projectId}` | `project:manage_members` on a project that the caller can see; in an organization that requires SSO, also `organization:manage_members` for an address outside its verified domains (`403` otherwise) | `202` with the invitation: `id`, `email` (trimmed, ASCII letters in lower case), `projectId`, `expiresAt` (24 hours), `mailConfigured`, `inviteUrl`. `400` for an address over 255 bytes. `429` past 20 a minute for an account, or 10 an hour to one address (per API replica) |
| `GET /project/{projectId}` | a project admin (`project:manage_members` on a project that they can see) sees every pending invitation of the project; another member of the project sees the ones they sent | `{mailConfigured, invites: [...]}`, each invitation as above |
| `DELETE /project/{projectId}/{inviteId}` | the same rule as the list | `200`; the link stops working and a queued mail is cancelled. An id the caller may not see is a `404`, as an id that does not exist or an invitation that was accepted meanwhile: the person is then in the project |
| `GET /mine` | the invitee | the pending invitations of the caller's verified email |
| `GET /{token}`, `POST /accept/{token}`, `POST /decline/{token}` | the invitee | an account whose email the identity provider has verified as the invited one; otherwise `403`. When the account holds another address, verified or not, the `403` names the invited one masked (`k***@example.com`) and `errors.details.reason` is `other_address`. No such pending invitation: `GET` `{}`, accept `404`, decline `202`. 30 lookups a minute per account, then `429`. Accept is `403` when the sender can no longer send it (the rule of `POST /invite`; not for an invitation of the operator console), and adds the organization and the project membership and uses the invitation up, all of it or nothing: one that a revoke or the person's removal from the organization ended first admits nobody (`404`). A project that moved to another organization meanwhile is a `409`: try again |

The people of a project see it, and so does an `OWNER` or `ADMIN` of its
organization. Anybody else gets the `404` of a project that does not exist on the
invite, the list and the revoke, also when their custom role holds
`project:manage_members` or `project:*`: a role opens the projects its holder is in.
`mailConfigured` is true when the invitation mail is handed to a mail gateway: a
gateway is set (the SMTP integration or `PROXCLOUD_MAIL_SMTP_HOST` with
`PROXCLOUD_MAIL_FROM`) and the durable invite outbox is off (it queues, and no
dispatcher sends from it). When it is false no mail was sent, and `inviteUrl` is
how the invitation reaches the invitee: the inviter copies it. `inviteUrl` is in
every answer, also when `mailConfigured` is true: the send is best effort, so a
set gateway does not mean the mail arrived (a wrong password, a disabled
template, an invitation made before the gateway was set). The link alone
does not let anyone join: accept matches the caller's verified email to the
invited one. An invitee can also sign in with the invited address without the
link; the console then shows the invitation on its start page (`GET /mine`).
`GET /api/v1/account/details` has `canConfirmEmail: true` when the caller's address is
not verified and the identity provider can mail them a confirmation: the realm has a
mail server and the session came with the account's own password. The console then
offers it. On a site without mail the identity provider cannot send a verification mail
either: the operator makes the account with the operator console's Create user,
whose address counts as verified ([auth.md](auth.md), "Accounts made by an operator").

`POST /invite` returns `400` if the address is already on a project member's account, even if that member has not
confirmed it yet. If another account has proved it owns the address, that account takes precedence.

An invitation made before v0.9.0 has no inviter stored: only a project admin
sees it. Both kinds of invitation compare addresses in one form (trimmed, ASCII
letters in lower case, every other byte as it is: no dot or plus rewriting, no
Unicode case folding); [auth.md](auth.md), "Invitation binding".

For **guest accounts**, both kinds of invitation use the address proven at first sign-in,
not a later profile address. This proof applies only to the guest's organization and its
projects. Both `/mine` lists omit other invitations. Looking up, accepting or declining
one of those invitations by token returns `403`, even for the same address in another
organization. The guest's address does not count as a confirmed email elsewhere.

`POST /api/v1/user` and `POST /api/v1/account/name` include `guest` on the guest's own
user record: `organizationId`, `tenantId`, `objectId`, `homeTenantId` and the original
`email`. `GET /api/v1/account/details` returns `guestSignInPath` (`/sso/{alias}`) for
a guest bound to a provider. `GET /organizations/{id}/members` shows only
`guest: {homeTenantId}`, and only in the organization that vouched for the guest.

`GET /organizations` and `GET /organizations/{id}` carry `ssoConfigured: true` when the organization has set up its own
identity provider and the caller holds `organization:manage_members`. Otherwise the field is absent. The settings of the
provider stay with `organization:manage_roles`. Both calls also carry `access: {grants, workloadIdentity}`, what the
operator has switched on, for a caller who sees no project and so cannot read it from `GET /init/{projectId}`.

Organization invitations (customer realm):

| Call | Who | Answer |
|---|---|---|
| `POST /organizations/{id}/member` `{email, role, projectIds}` | `organization:manage_members`; for a role other than `MEMBER` or `Basic` also `organization:manage_roles` and a role within the caller's own (`OWNER` from an `OWNER` only, `ADMIN` from an `OWNER` or `ADMIN`) | `202` with the invitation: `id`, `email`, `role`, `expiresAt` (7 days), `mailConfigured`, `inviteUrl`. The same answer whether or not an account has the address. `projectIds` listed: those, each a project of the organization that the caller can see (`400` otherwise, the same for one that does not exist); `[]`: none; omitted: every project that the caller can see now, which for an `OWNER` or `ADMIN` is every project of the organization at accept. `403` also when the address has a pending invitation that the caller may not revoke. `400` for an address over 255 bytes. `429` past 20 a minute for an account, or 10 an hour to one address (per API replica) |
| `GET /organizations/{id}/invites` | `organization:manage_members` (`404` for a caller outside the organization) | the organization's pending invitations, oldest first: `id`, `email`, `role`, `projectIds` (`null`: every project that the sender can see at accept), `invitedBy`, `expiresAt`, `mailConfigured`, `inviteUrl`; `Cache-Control: no-store` |
| `DELETE /organizations/{id}/invites/{inviteId}` | `organization:manage_members` and a role within the caller's own for the invitation's role (`OWNER` from an `OWNER` only), the rule of removing a member | `200 {}`; the token then admits nobody (accept `404`). `404` for an id that is not a pending invitation of this organization. Audit `REVOKE_INVITE` |
| `GET /organization-invites/mine` | the invitee | the pending invitations of the caller's verified email: `token`, `organizationId`, `organizationName`, `role`, `expiresAt` |
| `GET /organization-invites/{token}`, `POST /organization-invites/accept/{token}`, `POST /organization-invites/decline/{token}` | the invitee | an account whose email the identity provider has verified as the invited one; otherwise `403`, as for project invitations (masked address, `errors.details.reason`, `{}` / `404` / `202` when there is none, `429` past 30 lookups a minute). Accept is `403` when the sender can no longer give the role, and keeps the role of someone who is already a member. A project that the sender can no longer see is left out, the others are joined; with none left the person joins the organization alone |

`Basic` grants no permissions of its own and is never automatically added to projects (even with `projectIds` in the invitation). Creating or accepting a new `Basic` assignment requires `access.grants`; attempts when off return `403`, and a failed switch read returns `503`. Existing `Basic` members stay members and can leave with `DELETE /organizations/{id}/member/{sub}` on their own subject. `GET /organizations/{id}/roles` lists `Basic` only while grants are on or someone in the organization holds it. For operators, `GET /api/v1/admin/organizations/{id}` lists `assignableMemberRoles` including `Basic` while grants are on. `GET /billing-profile/{id}` hides the profile from a `Basic` member with the same `404` as a non-member.

A new invitation to the same address replaces the organization's earlier one. Somebody who
becomes a member another way, or is removed, loses the pending ones of their address. Nobody is a
member before they accept, so the member list shows only people who did. A member who came in
by accepting an invitation of either kind carries `joined` in `GET /organizations/{id}/members`:
`invitation` (`organization` or `project`), `method` (how the account signed in to accept: a
provider's alias, `local` for its password, `token` for a personal access token), `invitedBy`
(the sender's `sub`, absent for an invitation of the operator console) and `at`. The operator
console (`POST /api/v1/admin/organizations/{id}/member`) and the Admin API still add an
account directly.

Groups of organization members (customer realm, a signed-in person or a personal access token; no project token).
[auth.md](auth.md#groups) has the rules:

| Call | Who | Answer |
|---|---|---|
| `GET /organizations/{id}/groups` | `organization:read` | a list by name: `id`, `name`, `memberCount`, `grantCount`, `createdAt`, and for holders of `organization:manage_members` also `madeBy` and `idpGroup` (if mapped) |
| `POST /organizations/{id}/groups` `{name, idpGroup?}`, `PATCH /organizations/{id}/groups/{groupId}` `{name?, idpGroup?}` | `organization:manage_members`; setting a mapping also requires the right to give every live grant of the group | the group. `409` for a name already in use (case-insensitive), the 51st group, or a mapping with no configured, non-retired provider |
| `DELETE /organizations/{id}/groups/{groupId}` | `organization:manage_members` | `200 {}`. Deletes the list of its people and every grant given to it in the same transaction |
| `GET /organizations/{id}/groups/{groupId}/members` | `organization:manage_members` | a list by address: `sub`, `name`, `email`, `addedBy`, `createdAt`, `lapsed`, and `signedInAt` for provider members |
| `POST /organizations/{id}/groups/{groupId}/members` `{sub}` | `organization:manage_members`, and the right to give every grant of the group that has not ended | the person in the group; the same answer without a change when they are in it already. `404` for somebody who is not a member of the organization, `403` for the caller themselves, `409` for a mapped group or the 201st manual member |
| `DELETE /organizations/{id}/groups/{groupId}/members/{sub}` | `organization:manage_members` | `200 {}`; `404` when they are not in the group; `409` for a mapped group |

`idpGroup` matches the provider group exactly and must fit on one line of at most 256 characters. `""` clears the mapping;
omitting the field keeps it. Setting, changing or clearing the mapping removes existing group members. `lapsed` is true
for a provider member who last signed in at least seven days ago.

Creating or updating a group and adding a person by hand return `403` while access grants are switched off and `503`
when the switch cannot be read. Lists, group deletion and manual member removal remain available. A group of another
organization is a `404`, and so is the organization for somebody outside it. When the caller may not give a grant at a
project they cannot see, the `403` names the missing permission and not the project. Audit: `CREATE`, `UPDATE` and
`DELETE` of `ACCESS_GROUP` (a delete with the numbers of `members` and `grants`); `CREATE` and `DELETE` of
`ACCESS_GROUP_MEMBER` with `member.sub`; and one `UPDATE` with the `joined` and `left` group names when a sign-in
changes group membership.

Organization single sign-on (customer realm): `GET` and `PUT /organizations/{id}/sso` require
`organization:manage_roles`. Both return `guestsPossible` (the provider identifies a single
Microsoft Entra tenant) and `guestAccess`. An active provider that admits guests also returns
`guestSignInPath` (`/sso/{alias}`). The operator list `GET /api/v1/admin/sso` (`admin:sso:manage`)
includes `guestAccess` for each provider.

On `PUT`, omit `guestAccess` or send `null` to keep its value. Set it to `""` to turn it off
(the default). When `guestsPossible` is true, `"invited"` admits B2B guests with a pending
organization invitation at first sign-in. They join only on acceptance. `"all"` also admits
B2B guests without an invitation. Only `"all"` with `autoProvision: true` grants a guest the
mapped or default role and default projects on `POST /user`. An unsupported value or provider,
or a guest in `breakGlassSubs`, returns `400`.

When setting or changing `defaultRole` (default `MEMBER`),
`groupRoleMap` or the `groupsClaim` used by the map, the caller must hold every permission
of each mapped custom role, including the default. The same holds for a save that turns on
`autoProvision`, or that enables the provider or switches `guestAccess` to `"all"` while
`autoProvision` is on, even with the mapping unchanged. `POST /organizations/{id}/sso/domains/{domain}/verify`
applies the same check when extending the mapping to a new domain. A missing permission
returns `403` with `errors.details.permission`. Other settings can be saved with the mapping
unchanged. A new or changed mapping to `Basic` requires access grants to be on; saved mappings continue to provision `Basic` members when off. Changing `groupsClaim`, enabling the provider, admitting guests or more of them with `guestAccess`, or verifying a new domain also requires the right to give every live grant of every mapped access group, even when `autoProvision` is off. Deleting the provider clears access group mappings and their member rows. See [role mapping and provisioning](auth.md#per-organization-sso-guard).

`DELETE /organizations/{id}/sso` also requires `organization:manage_roles`. Removing an Entra
provider removes its guests from the organization and its projects, revokes their personal
tokens, and clears their email verification. If no owner would remain, the request returns
`409` before retiring the provider. If identity-service cleanup fails with `502`, retry the same
request; the retired provider cannot be used in the meantime.

`POST /auth/sso/discover` is public. Supply one of `{"email":"name@example.com"}`,
`{"invitation":"<organization invitation token>"}`, or `{"provider":"<guest sign-in alias>"}`.
The email form matches a verified domain, not a guest account. The other two forms find an
active Entra provider only if it allows guests. An invitation must still be pending, and the
address must not be in a verified or reserved domain. The response is `data.found: false` when
nothing matches, or `data.found: true` with `alias` and `providerName`. Supplying more than one
field returns `400`. All forms share a limit of 30 requests per minute per client IP (`429`).

Server power actions: `START`, `STOP`, `REBOOT` (asks the guest to restart) and
`HARDREBOOT` (resets the VM without the guest's help, for a guest that hangs;
the console offers it under More actions). `SHOW_CONSOLE_OUTPUT` answers an
empty string on Proxmox: the Proxmox API has no call that returns a VM's past
serial output, so there is no console log tail. Use the serial console.

**Server power actions answer at acceptance (Proxmox).** `POST
/api/v1/project/{id}/cloud/{resourceId}/action` with `START`, `STOP`, `REBOOT`
or `HARDREBOOT` answers **`200`** with the server's row as soon as Proxmox
accepts the task (its UPID exists), not when the power change is over: a soft
`STOP` gives the guest up to 60 seconds to shut down and then powers it off, and
a soft `REBOOT` waits for the guest to react, both in the background. A change
Proxmox refuses at once keeps its error at the call: `409` for a server that is
not running (`REBOOT`, `HARDREBOOT`) or whose host is down, `409` "The server is
busy with another operation" for a lock timeout, `502` for a provider error. A
power action on a server already in the state asked for (`START` of a running
server, `STOP` of a stopped one) is a no-op `200`. A `STOP` that races a start
returns `409`, including while HA still requests a start but QEMU is stopped;
retry once the server has started. If HA is in error and cannot start the server,
you can disable protection (`DISABLE_PROTECTION`) and retry `STOP` without HA.
If the portal cannot record the stop, it returns `503`; retry the stop. Starting
a server, changing its security groups, or enabling or disabling protection returns
`409` while backup restore recovery is pending, and after a restore that lost the
disks until a backup is restored.

- When the task ends, the row takes the live state (for a Protected server,
  after its HA stack has moved it, up to a minute). The next state sample (about
  a minute) or a full sync does so as well.
- A task that ends failed sets `data.server.fault.message` on the row, with the
  reason: "Server … did not respond in time…" when Proxmox ended the task on a
  timeout (after a soft reboot it adds that a new server installs updates in
  its first minutes and does not restart until they are done; try again a few
  minutes later), a busy message for a lock timeout, or a general "The power
  action on server … did not complete" otherwise. Only the
  latest accepted power action of a server reports its outcome: a later
  accepted action supersedes an earlier one, so the earlier task's failure is
  not written on the row and its outcome is ignored (its late state refresh is
  skipped too). A sync or a refresh carries the fault over (so a later read
  still shows it), and the next power action that Proxmox takes (including a
  no-op) clears it.
- If the API process that accepted the task stops, another process follows it
  (the durable job `pve.server.power/v1`, [durable-jobs.md](durable-jobs.md));
  when the outcome could not be read for 20 minutes the row says the outcome is
  not known, and the next sync puts the row in the state the server really is
  in.
- On a server without the job store wired (tools, tests) the request waits for
  the task itself, as it did before: a task ended on a timeout answers `409`
  "Server … did not respond in time…".

Proxmox connection test: `POST /api/v1/admin/service/proxmox/auth`
(`admin:service:read`) tests a connection and stores nothing. The body takes
`apiUrl`, `apiUrls` (other nodes or a VIP to fail over to), `tokenId`,
`tokenSecret`, `caCert`, `fingerprint` and `insecureTls`. With
`?externalServiceId=<id>` and a blank `tokenSecret` it tests the stored provider
with its stored secret. For a caller with `admin:service:manage`, the fields the
body does carry then replace the stored ones for this test (an empty string
clears one), so an edited form can be tested before it is saved. From v0.20.0 the
stored secret goes only to the stored addresses: a test at a new one in `apiUrl`
or `apiUrls` needs `tokenSecret` in the body and is `400` without it
([a stored credential stays with its server](#credentials-of-a-provider)). A
caller with read access only always gets the stored connection. The route is a
read and is not in the admin audit log, except for this: a test that sends the
stored secret with another list of addresses, `caCert`, `fingerprint` or
`insecureTls` than the stored one writes a `CONNECTION_TEST` event on the provider (`EXTERNAL_SERVICE`),
whatever the outcome, with the actor, the fields that differ and the addresses
tested. The secret itself is not in the event.

By default the first failed check is a `400` with the reason, and a pass is
`200 {version, nodes, storages, sdnZones, pciMappings, warnings}`. The installer
depends on this. With `?checks=all` a failed check is not an error: the answer
is `200` and also has `checks`, one row per check that could still run:

```json
{"data": {"version": "9.2.1", "warnings": [], "checks": [
  {"id": "connect", "status": "ok", "message": "Reached Proxmox VE 9.2.1."},
  {"id": "firewall-datacenter", "status": "fail", "message": "Proxmox preflight failed: the datacenter firewall is disabled, …"},
  {"id": "privileges:/pool", "status": "warn", "message": "Token lacks VM.Audit on /pool (see docs/proxmox-permissions.md)"}]}}
```

`status` is `ok`, `warn` (it works, but wants attention) or `fail`. A check with
several findings puts one on each line of `message`. Rows after `connect` or
`token` are missing when that one failed, because nothing else can run.

| `id` | Checks | Worst status |
|------|--------|--------------|
| `connect` | The address answers and its certificate is trusted | `fail` |
| `token` | Proxmox accepts the token; `warn` for a `root@pam` token | `fail` |
| `firewall-datacenter` | The datacenter firewall is on | `fail` |
| `firewall-nodes` | Every online node runs the nftables firewall | `fail` |
| `public-networks` | Stored provider: no public network on a management bridge | `fail` |
| `privileges:<path>` | The token holds the `ProxCloudPlatform` privileges on that ACL path (`/`, `/nodes`, `/pool`, `/sdn`, `/sdn/zones`, `/storage`, `/mapping/pci`). One row `privileges` when they cannot be read | `warn` |
| `mint-scope` | Only when it applies: the token holds `User.Modify` or `Permissions.Modify` on `/`, `/access` or `/access/groups` (it could create an API token for any user, `root@pam` included) or `Permissions.Modify` on `/pool` (it could write any role on every pool). The message says what to run | `warn` |
| `store-reach` | Stored provider: tenant networks cannot reach the network stores | `warn` |
| `boot-iso` | Stored provider: the Kubernetes bootstrap ISO store is usable | `warn` |
| `sdn-reload` | Stored provider: unresolved node reload failures observed after a cluster SDN apply. Present only when there is a finding. Messages name the nodes and the repair, and also appear in `warnings` and in `configNotes` on `GET /api/v1/admin/service/{id}` (`admin:service:read`). The health sync clears each finding after a later successful SDN reload on that node or when cluster membership confirms the node is no longer listed. | `warn` |
| `csi-vmid` | No guest has VM id 9999, the id proxmox-csi names its volumes after (`vm-9999-pvc-<uuid>`). In use: the message says never to destroy that VM with "Destroy unreferenced disks owned by guest", and it is in `warnings` too. An id that could not be read is a `warn` row only | `warn` |
| `gpu-mappings` | Stored provider with `config.gpus`: the token sees at least one of the PCI mappings named there. Seeing none, it is in `warnings` too: every create of a GPU server is refused. The message names the mappings and the right to grant | `warn` |
| `version` | Proxmox VE 9.2 or later | `fail` |
| `template-pool` | The pool `pc-templates` exists. When it does not, the first template import creates it (`Pool.Allocate` on `/pool`); `pveum pool add pc-templates` is only for a token without that privilege | `warn` |
| `import-store` | Some storage takes `import` content (an attached ESXi host, storage type `esxi`, does not count: it is read-only). Stored provider with `importStorage`: that storage exists, takes it, and the token can delete files there | `warn` |
| `zone` | Stored provider: a default tenant network zone is configured, and Proxmox has no zone of that id with another type | `fail` |
| `cidr-pool` | Stored provider: `cidrPool` is an IPv4 range of /24 or larger; `warn` when it overlaps a management network of the nodes, or when a node's networks could not be read (that node was not compared) | `fail` |
| `network-cidrs` | Stored provider with a malformed `blockedCidrs`, `sandboxCidrs` or `peerBlockedCidrs` list. Absent when all lists are valid. | `fail` |
| `storage-profile` | Stored provider: a default storage profile is configured and exists | `fail` |
| `frr` | Stored provider with an EVPN zone: `frr-pythontools` is installed on every online node | `warn` |
| `tenant-dns` | Stored provider whose tenant networks have no DHCP (absent otherwise): no DNS server of an online node, which servers and load balancers there are given when neither they nor their OS template have a `nameserver`, is in a management network of the nodes, `blockedCidrs`, `sandboxCidrs` or `cidrPool`, or is a loopback address, which makes a server ask itself. The message names the DNS server, the node and the network. `warn` too when a node has no IPv4 DNS server, or when its DNS servers or a node's networks could not be read. `ok` does not mean that the DNS servers answer: nothing is asked. On a VLAN zone the site's router decides whether a management network is reached, so the row can warn where names resolve. A `nameserver` set on a server or an OS template is not read: the row can warn where every template has one that is reached, and be `ok` where a template has one that is not ([DNS servers of customer servers](cloud-integration.md#dns-servers-of-customer-servers)) | `warn` |
| `media-store`, `media-nodes`, `media-privileges` | Stored provider with `config.media.storage`, for a caller with `admin:service:manage`: the storage is for customer ISOs alone, nodes run a qualified Proxmox build, and the Kubernetes and seed inventory tokens cannot change the storage. The `server-media` offer needs all of them | `fail` |
| `media-install`, `media-staging`, `media-url`, `media-upload` | As above: which node can install a server from an ISO and what the others lack, the API's ISO staging, and each source. No part of the offer's own checks ([customer ISOs](customer-iso.md#what-the-check-shows)) | `fail` |
| `media-files` | As above: files on the customer ISO storage that no import record names. They are never adopted or deleted | `warn` |
| `kubernetes-gpu:provider`, `:cards`, `:rights`, `:image`, `:geforce`, `:price` | From v0.19.0. Stored provider with a mapping of [cards for Kubernetes nodes](managed-k8s.md#check-what-is-missing) (absent otherwise): what is missing before a customer can make a node group with GPUs, on the connection that is tested. A mapping marked without an `alias` has `:cards` alone | `warn` |
| `other-clusters` | Only with another Proxmox provider: this cluster is not registered twice. Stored provider: also checks its region, address ranges, VLAN tags and live ASN, and reports missing or conflicting peer fences ([Several Proxmox clusters](cloud-integration.md#several-proxmox-clusters)). It is in `warnings` too | `warn` |

The rows from `version` to `kubernetes-gpu:price` exist only in `checks`: they never turn the default
call into a `400` and never add to `warnings`.

**After the save, the same two reads run on every services sync.** A site passes `firewall-datacenter` and
`firewall-nodes` once, at Test connection; the switch can be turned off, or a node added on the legacy firewall,
later. Each sync cycle (15 minutes) reads both again for every enabled Proxmox provider and stores the answer on the
provider as `config.firewallEnforced`:

```json
{"ok": false, "reason": "the datacenter firewall is switched off (Datacenter > Firewall > Options): no security group, address filter or tenant isolation rule is enforced", "at": "2026-11-30T10:00:00Z"}
```

| Field | Meaning |
|-------|---------|
| `ok` | `false`: Proxmox enforces no rule on this site, or not on every online node |
| `reason` | Why, for the operator; it names nodes, and VMs when a VM names a group that is gone. It also names a node whose firewall service fails to apply the rules, when the token may read [the node's log](proxmox-permissions.md#the-nodes-firewall-log). Absent when `ok` is `true` |
| `warning` | The product's rules that Proxmox skips because they name an IP set the cluster does not hold, for the operator. Absent when there is none; it never makes `ok` false |
| `unfinishedClones` | The VMs that a clone left when it was cut off and that hold back the delete of their project's security groups, each with its node and the commands that remove it, for the operator. Absent when there is none; it never makes `ok` false |
| `at` | When the sync last read the site. A site that cannot be asked keeps its last state and its last `at`. With the switch read as off, a node that cannot be asked does not hold the answer back |

The key is absent until a sync has read the site. The sync is its only writer. A change of `ok` or of `reason` is
one `ERROR` log line with `alert=pve_firewall_not_enforced` and one audit event `FIREWALL_NOT_ENFORCED` on the provider
(the reason is its error message); the pass that reads an enforcing site again writes one `FIREWALL_ENFORCED`. A pass
that reads what the last one read writes only `at`.

Besides the two options the check reads every VM's rule list (every VM the token can see, whoever made it) and the
rules of the product's groups (tenant groups, comment `st:...`; sandbox generations, comment `proxcloud:...`):

- A VM whose rule list names a security group the cluster does not hold makes `ok` false, with the node and the VM
  in `reason`. Proxmox then applies no firewall change on that node at all, keeps the node's last rule set and still
  answers every write with `200` (measured in the v0.14.0 firewall spike). From v0.19.1 the check first takes such a
  reference out when the VM is in a project's pool and the name has the form of a tenant group (`g` and seven lower-case
  letters or digits): one `WARN` log line, and `ok` is not false for it. It is reported as before when the VM or the
  name is not the product's, when the delete fails, and while the cluster holds no tenant group at all (a lost
  firewall file, whose references are right again once it is back). From v0.20.0 an image loses every reference to a
  tenant group, also to one that is there: a server made from the image gets its own groups.
- A rule of the product's groups that names an IP set the cluster does not hold is the `warning`: Proxmox skips that
  rule alone, and as every such rule is an ACCEPT it allows nothing until the set is there again. A change of the
  warning is one `WARN` log line; it writes no audit event.
- A rule that is not the product's, also one that names an IP set that is gone, changes nothing.

A group or set missing from the first list is looked up once more in a list read after the rules: one made while the
check reads (a group made and then attached, a set made and then named) is not reported.

A VM or group that cannot be read is an unanswered read, as a node is: without anything found the stored state
stays. Nothing is refused, and nothing else is repaired: servers and groups can still be created on such a site.

A project's console gets the flag without the reason: each Proxmox entry of `GET /api/v1/project/{id}/service`
carries `firewallEnforced: {"ok": bool, "at": time}` once a sync has read the site, and no such key before.
Each Kubernetes entry of the same list carries `kubernetesBlockVolumes: {"available": bool, "existing": bool, "message": string}`
(from v0.17.0): whether a cluster this project makes there gets StorageClasses for block volumes, as far as the settings say
(Proxmox is not asked). `available` is true when a cluster of every offered version gets one, by the stores of the node
the version's image names first, and false when no version is offered. `message` is there when it does not, and tells
the customer what follows and to ask the operator, with the versions when others do get them; the reason is the
operator's (`…/block-volumes` below). `existing` is true when any Proxmox provider of the project has them and a storage
profile that can be a class, whatever chart new clusters get: a cluster without block volumes may then get them with
`ENABLE_BLOCK_VOLUMES`, which looks at the provider and the chart the cluster runs on. It is always false where the
Kubernetes provider runs shared workers: that action is refused there.
It also carries `kubernetesHA: {"available": bool, "message": string}` (from v0.17.0): whether a cluster there may have
three control plane replicas. `message` says why not: the shared etcd does not have three members in service, or
all of them are on one machine. Beside `available: true` it says that the portal cannot tell how many members there are, or that they are on fewer than
three physical nodes. Each database entry carries `databasePlacementNote` (from v0.17.0) where several
instances of one database can share a physical node: one sentence for the customer. Elsewhere the key is absent.
`databaseMaxNewReplicas` (from v0.17.0) is the most instances a *new* database can have there, when that is less than its
engine offers. An existing one is not held to it: `SCALE_REPLICAS` moves a postgresql or ferretdb database to the provider's chart where that is needed.
`databaseAutoscaleRefusal` (from v0.17.1) is one sentence for the customer where autoscale cannot be turned on, as on a
managed-services platform: `SET_AUTOSCALE` with `enabled: true` answers `400` with the same sentence there, and `enabled: false` still
turns it off. Elsewhere the key is absent.

**Whether network changes are paused.** A network change ends in an SDN apply, which reloads the network of every
node and commits every staged SDN edit. The portal refuses it, before it stages anything and once more right before
the apply, while one of these is true (`pve.Service.BeforeApply`):

- A node holds a leg that was added by hand on the bridge of a managed-services installation: Proxmox reports
  `error <bridge>` for it, and the reload would remove it and cut every tenant cluster and managed database off the
  platform. Asked only where a node may need a leg, by the same condition as the node leg command: the bridge is a vnet
  of a VLAN zone, and the default zone of the installation's provider is no VLAN zone (or a tenant's network is left in
  a zone of another kind). The installation may be another provider's: two providers can be the same cluster, so each of
  them is paused, and `applyGuard` counts for the provider that makes the change. An IPv6 address that a node took from
  a router advertisement on that bridge, and a connected address that was added with `ip addr add`, read the same and
  pause too; [managed-services.md](managed-services.md#the-path-from-tenants-to-the-platform) says how to end each.
  An installation is one that the console made: for a services cluster that the installer built no leg is looked for.
- On such a bridge a node has not loaded the running SDN configuration (`pending`, "too old"): Proxmox then does not
  compare, and a leg would not show. A node with no SDN file yet has no such bridge and pauses nothing.
- A node has a network edit that was saved and not applied (`changes` in `GET /nodes/{node}/network`): the apply would
  activate it.
- The SDN configuration has an edit that is not ProxCloud's: a zone or vnet in state `changed` (ProxCloud makes and
  deletes them and never changes one; a project's own zone that is made again while its delete still waits for an apply
  gets the values it runs with), or a vnet in state `deleted` that has no ProxCloud alias. A new zone or vnet
  pauses nothing. Staged edits of subnets, controllers and fabrics are not seen.
- A node cannot be read. Every node is asked except one that Proxmox calls `offline`, which no apply reaches; the
  error is in the log of the API.

Proxmox also has an SDN lock of its own, which a tool that changes SDN holds, and so does a runner site preparation.
While somebody holds it, Proxmox refuses every SDN write, and the change answers the same `409`. No read shows that lock,
so `config.networkChanges` stays `ok`; the refused change writes the `ERROR` line `alert=network_changes_paused` with the
reason and the command that ends a left lock ([github-runners.md](github-runners.md)).

If the second check refuses, a network that was being created is taken out again; a delete or a subnet change stays
staged, and the next change that goes through applies it. A list of nodes or an SDN configuration that cannot be read
fails the change with a `502`. An apply that is not known to have ended (it takes more than 10 minutes, or Proxmox
stops answering) is not followed by a second one.

The sync asks the same on every cycle, unless a network change is in progress, and stores the answer as
`config.networkChanges`, absent until it has read the site:

```json
{"ok": false, "reason": "Proxmox reports \"error plat140\" on node pve1: ... Run the node leg command on that node (Managed services, step 3) before anything else applies the network", "at": "2026-12-22T10:00:00Z"}
```

A change of the answer is one `ERROR` log line with `alert=network_changes_paused` and one audit event
`NETWORK_CHANGES_PAUSED` on the provider (the reason is its error message), then one `NETWORK_CHANGES_RESUMED`. A site
whose list of nodes or SDN configuration cannot be read keeps its last state. The provider's page shows it, and `GET /admin/setup/status` has it as the
item `networkChanges` of the step `network` while it is paused. The stored state decides nothing: every change reads
the site itself, so the first one after the repair goes through. `config.network.applyGuard: "off"` (default `on`,
anything else is a `400`) switches the refusals off, and `config.networkChanges` then reads `ok`; an installer run
writes `config.network` anew and so switches them on again. The check sees neither a
leg that is already gone, nor one that a file of the node adds, nor one made by hand on a bridge that has any other
`iface` stanza on the node, wherever it is written: Proxmox shows the state of one stanza only, and then not of the one with the fault
([managed-services.md](managed-services.md#the-path-from-tenants-to-the-platform)), and an apply on Proxmox's own pages
does not ask it. The installer asks before its own applies (`installer/playbooks/tasks/sdn-apply-check.yml`), for a leg on
`services.network.bridge` only.

After each apply of its own ProxCloud looks whether tenants still reach the platform. Right before the apply it writes
`config.networkApplied` (`{"since", "at"}`: the last apply, and the first one of the 10 minutes before it, or
the start of those minutes when applies go on for longer). The job `pveStateSync` then reads the workers of the tenant clusters every minute, for 12 minutes
after `at` and for as long as the path is lost, and stores `config.tenantPath`, absent until the first look:

```json
{"ok": false, "nodes": ["pve1"], "reason": "after the network change of 2026-12-24 10:00 UTC the workers of tenant clusters on node pve1 stopped reporting to their API servers, ...", "at": "2026-12-24T10:02:15Z"}
```

`nodes` are the Proxmox nodes on which not one worker reports to its API server although its server runs, and at least one
stopped after the apply. A node stays there until a worker on it reports, or until no worker is left on it: one whose
server is stopped, or is not found, or whose node is down does not clear it, nor does a Kubernetes provider that cannot be
read. The machines of the separate sandbox cluster do not count: they do not use this path. A node that is new in `nodes` is one
`ERROR` log line with `alert=tenant_path_lost` and one audit event `TENANT_PATH_LOST` on the provider; when the last one is
gone there is one `TENANT_PATH_RESTORED`. A save of the provider keeps both keys as they are stored. The provider's page shows it, and
`GET /admin/setup/status` has it as the item `tenantPath` of the step `network` while there are any. It refuses and repairs
nothing. What it does not see:
[managed-services.md](managed-services.md#after-a-network-change-the-test-of-the-path).

With `?checks=all` a caller with `admin:service:manage` also gets `bridges`,
the bridges of every node as `{node, iface, type, cidr, management}`
(`management`: the bridge carries the node's own address or a default gateway,
so it cannot be a public network), and, when the connection was refused over the
certificate, `presentedFingerprint`: the SHA-256 of the certificate the server
presented, in the form `fingerprint` takes. Pinning it without comparing it to
`pvenode cert info` on the node is trust on first use.

Proxmox setup script: `GET /api/v1/admin/setup/proxmox-script`
(`admin:service:read`) answers, as `text/plain`, the shell script an operator
runs as root on a Proxmox node to create the portal token's role, pools, user,
token and ACLs. Query: `tokenId` (default `proxcloud@pve!platform`), `gpu`
(`true` adds the `/mapping/pci` ACL; default `false`) and `importStorage` (adds
`PVEDatastoreAdmin` on that store). `managedServices=true` adds the identities
of managed services: the CAPI and CSI users and tokens, pool `proxcloud-seed`,
their roles and ACLs, with `bootStorage` (required) and `isoStorage` (default
`local`), and with `importStorage` the mint role on that store too. From v0.19.0 it also gives the portal and `capmox@pve` their rows on every PCI
mapping of NVIDIA cards whose id begins with `k8s-`
([GPUs for Kubernetes nodes](proxmox-permissions.md#gpus-for-kubernetes-nodes)), found when the script runs. Either store
without `managedServices=true` is a `400`. `installation=<id>` answers the root
command of that managed-services installation instead: the stores are the
installation's, `tokenId` defaults to its provider's, and the command marks the
two platform tokens with the comment `proxcloud:<id>`, stops before any change
on one that exists without that comment and whose secret the portal does not
hold (a stored secret counts only when one read with it succeeds: a `401` from
Proxmox means not held, and a Proxmox that does not answer is a `502` with no
command), prints no secret, and ends with one line `PC-ENROLL:…` that carries the
secrets of the tokens it made (see the credentials route). It goes without
`managedServices` and the three storage parameters (`400`); an unknown id is a
`404`. `installation=<id>&leg=<address or empty>` answers only the node leg command of
that installation: `leg` is the node's own address on the platform network, empty to
keep the one the node has. It goes with `installation` alone. It is a `400` with the
reason where the command does not belong (mode `routed`, a VLAN tag, a platform bridge
that is no vnet of a VLAN zone, a default zone of kind `vlan` while no tenant network is
left in a zone of another kind) and for an address
outside the network or used by the installation, and a `502` when Proxmox cannot be
read ([managed-services.md](managed-services.md#the-path-from-tenants-to-the-platform)). A value that is not a plain id is a
`400`. The script and what it does are in
[proxmox-permissions.md](proxmox-permissions.md#portal-token-script) and
[Managed services](proxmox-permissions.md#managed-services).

ESXi source script: `GET /api/v1/admin/setup/esxi-script` (`admin:service:read`)
returns a [script to run on one node](proxmox-permissions.md#esxi-import-sources)
as `text/plain`. Supply `storage`, `host` and `username`. `tokenId` defaults to
`proxcloud@pve!platform`. `skipCertVerification` and `disconnect` default to
`false`. Set `skipCertVerification=true` only on a fully trusted network. Run connect
again to grant missing permissions. For removal, set `disconnect=true` with the same
storage ID, host and user. The script asks for the ID on the node and refuses to
remove a source used by a local VM. Never send a password. The endpoint rejects
extra or repeated parameters and request bodies.

ESXi source inventory (`admin:service:read`, a Proxmox provider). Both calls only read.
`GET /api/v1/admin/service/{id}/esxi-vms?node=<node>&storage=<ESXi storage>` answers the VMs the source lists:
`[{"volid": "vm-source:ha-datacenter/store1/web/web.vmx", "name": "web"}]`.
`GET /api/v1/admin/service/{id}/esxi-vm?node=<node>&volume=<volid>` answers one of them; pass its `volid` as the
list gave it, percent-encoded. The answer has `volid`, `name`, `uuid`, `firmware` (`bios` or `uefi`), `osType`,
`scsiHw`, `vcpus`, `memoryMiB`, `disks` (`volid`, `size` in bytes, in boot order), `nics` by slot (`model`,
`macaddr`), the `warnings` of Proxmox, `observedPower` (`on`, also for a suspended VM, or `off`) and `readAt`.
`observedPower` is not a lock: Proxmox reads the power state again only after about 30 seconds, and the VM can start
at any time. `400`: the node is not an online node of the provider, or the storage is not an enabled ESXi source
there. `404`: the source does not list that `volid`. `409`: the VM has to change in VMware first (snapshots, no BIOS
UUID). `502`: Proxmox or the source cannot be read; an unavailable source is never an empty list.

**Lists that could not be read.** From v0.20.0 a list, a count or a search whose source could not be read answers an error and
never an empty list or a 0: the project's services, locations and menu, `quota-usage`, `search`, `LIST_EVENTS`,
`sandbox-paused`, `sandbox-templates` and snapshots, and for operators `/admin/stats`, the service regions,
OS images, flavors and `unpriced-flavors`. Try again; do not take the error for "there is nothing".

Quota usage: `GET /api/v1/project/{id}/quota-usage` answers the limits that apply to the project (`limits`) and,
for a Proxmox project, what is in use against them: `compute` (`instances`, `cores`, `ramMb`), `storage`
(`gigabytes`) and `network`. Each figure is `{used, reserved, limit}`, with a negative `limit` for none. `reserved`
(from v0.17.0, 0 before) is the room between the workers and the maximum of clusters that autoscale: the quota check
counts it as in use. `gpu` has `limits`, `usage` and, from v0.19.0, `reserved` per GPU model, over all of the project's locations:
`reserved` is what the node groups of its clusters may have beyond the nodes that run and, from v0.20.0, the GPUs of
physical servers that are being installed or erased. It counts as in use too.
`network.floatingIps` is the count the quota check itself uses (the project's public address allocations, not the
`FLOATING_IP` rows, which the metering derives from them a sample later), and `network.addresses` lists those
addresses, so the list is always as long as `used`: each has `ip`, `networkId`, `since`, a `kind` and what holds
it. `server`: a server's public NIC (`name`, `resourceId` = the server). Both fields are omitted if the address
is retained after that server disappears, even if another server takes its number. `loadBalancer`: a load balancer's own
address (`name`, `resourceId` = the balancer). `service`: a Service of a Kubernetes cluster (`name` =
`namespace/name`, `cluster`, `clusterName`, `resourceId` = the cluster's balancer). `app`: an address that the create of
an app took for a server that is not built yet (`name`, `resourceId` = the id of the app's row); later it is the `server`'s. `kept`: an address a cluster
keeps after its Service went. `releasing`: a Service's address on its way back to the pool, which counts until the
appliances have let go of it. `held`: a former mail app address kept out of the pool while DNS may still point to it.
It counts against the project quota while held, but is not billed. A refusal such as `Quota exceeded for floatingIps: 5 in use, 1 requested, limit 5`
names the same five. `network.networks` is the networks figure. When the allocations cannot be read the answer
carries no `network` and a line in `warnings`.

On a sandbox service the answer also carries `functions: {limits: {functions, vcpus, ramMb}, usage: {functions,
vcpus, ramMb}}`: the project's function quota in force there and what its functions hold of it. The usage is
reserved, not measured: `cpuMillis` and `memoryMi` times `maxInstances` of every function, running or not
([managed-functions.md](managed-functions.md#quota)). Absent where the service offers no functions and holds none
of the project.

**Several sandbox locations** (from v0.18.0). A project can be on more than one sandbox service. What makes something new,
`POST /project/{id}/cloud` with type `SANDBOX`, `POST /project/{id}/sandbox-api-keys`, `POST /project/{id}/functions`,
`GET /project/{id}/sandbox-templates/capabilities` and `POST .../sandbox-templates/import`, then has to name the service with
`x-service-id` or `?serviceId=`; without it the answer is `400` with the ids. A service that is switched off counts. For
functions only the services with functions on count. With one service nothing has to be named, as before. The other
template routes run where the template in the path is; a name or alias that two locations have is a `400` unless the
request names the service. A template request that names a sandbox service, `GET /project/{id}/sandbox-templates` too,
lists and finds the templates of that one only; any other template is a `404`, and a service the project is not attached
to a `400`. Keys, templates and functions carry `serviceId` in the answers. The lists `GET /project/{id}/functions` and
`GET /project/{id}/sandbox-templates` answer all locations, or with `?location=<id of a Proxmox service of the project>`
leave out what is known to be in another one (`400` for any other id). What is on a sandbox service that is switched off,
or that names no Proxmox service, stays in both. The lists of keys and of functions ignore a named service: go by the
`serviceId` of each entry ([managed-sandbox.md](managed-sandbox.md#51-keys)).

**Sandbox template aliases.** `POST` and `DELETE /project/{id}/sandbox-templates/{templateId}/aliases` take at most
19 entries in `aliases`, including duplicates. More entries return `400`. These operations do not change the primary name.

**Managed sandbox builds.** `POST /project/{id}/sandbox-templates/builds` requires an explicit sandbox service (`x-service-id` or `?serviceId=`) and uses its pinned built-in `base`, including in an empty project. `POST /project/{id}/sandbox-templates/{templateId}/builds` uses a ready template in this project. Both take `{"name":"my-tools","steps":[{"type":"RUN","args":["echo ready > /opt/build-marker"]}]}` and return `202` with `data.{templateID,buildID,status}`. A name or alias already in use returns `409`. If the parent changes after the server reserves the new template, the request returns `409` and leaves the failed child under its name. Repeating the same POST then returns a name conflict. Use a different name, or check and remove the failed child before retrying. Read `GET /project/{id}/sandbox-templates/{templateId}/builds/{buildId}/logs?logsOffset=0` for progress. `capabilities` reports `buildEnabled`, `buildReason` and, when the collection route lacks a usable base, `baseBuildReason`. Managed builds use 1 CPU, 2 GiB memory and 10 GiB disk for at most 30 minutes. COPY and uploads are refused.

Functions: `/api/v1/project/{id}/functions` (list, create), `/functions/{fn}` (get, `PATCH`, `DELETE`),
`/functions/{fn}/deployments`, `/functions/{fn}/rollback` (`{deploymentId, registryAuth?}`),
`/functions/{fn}/action` (`{action: suspend|resume}`), `/functions/{fn}/logs?tail=` and `POST
/functions/{fn}/token` (mints the caller token of a public endpoint, `{token, tokenSetAt}`, shown once); reads need
`project:cloud_resource:read`, everything else `project:cloud_resource:manage`. `GET`, `POST` (`{hostname}`, `202`) and
`DELETE` (`202`, or `204` without one) `/functions/{fn}/domain` are the custom domain of a public function; the `POST`
also needs `project:cloud_resource:api_access`, and a project token of level `full`. They answer `{hostname, url, status,
reasonCode?, trafficRecord, checkedAt?, certificateNotAfter?, removalAt?}`; the statuses, the reasons and the refusals are in
[managed-functions.md](managed-functions.md#custom-domains). Functions are off by default.
Operators can [switch them on](managed-functions.md#switching-functions-on) on a managed platform with shared
sandbox placement and a capable BOM. Where the provider does not offer functions, `GET` and `DELETE` still work
for existing records; all other routes answer `403 functions are not offered here`. Without a function service,
every route answers `503 functions are not configured`. Operations that start usage answer `503` if a provider
release gate fails or the job scheduler is off, except for the Buildpacks offer check described below. The bodies, the statuses, what is refused as not offered (`gpu`, `domains`: `400`; a Dockerfile `source`: `400` where GitHub Builds, below, is off for the project; `exposure: public`
and `publicRateLimit` where the provider's `config.sandbox.functions.public` block is off or does not name the
project: `400`), the public endpoint (`exposure`,
`auth`, `publicRateLimit`, the mark on the Deployment), the outbound rules (`network {allowInternet, allowOut,
denyOut}`: rules that keep anything out are refused with the reason where the cluster cannot take the function's
policy, `400`, and `allowInternet: false` also unless the cluster's site-wide internet allow for functions reads as
gone, `400` or `503` (the managed sandbox chart pinned by the platform BOM does not grant that read); a change of the
rules of a function that has its policy is refused, `400`, where the cluster no longer takes it; a rollback that widens them answers a `warning`), a key the route does not take and a number written
as `0` (`400` both), the
write-only `secrets` and `registryAuth` (`503` and nothing stored without the portal's encryption key), the tag a function
follows (`imageFollow {tag, paused}` or `null`, on `PATCH` only: `400` for an image outside `docker.io`, `ghcr.io` and `quay.io`,
with registry credentials, or when following starts together with a change that deploys; `409` during a deployment and before one has worked),
an `image` of the project's own container registry (deployed by the digest its tag names, without `registryAuth`: `400` with it,
for another project's image and for one that is not there; `503` while the registry does not answer, also for any other deployment of
such a function), the quota (`429`) and the off states are in
[managed-functions.md](managed-functions.md). The operator sets a project's function quota with
`PUT /api/v1/admin/project/{id}/function-quota` (`{functions, vcpus, ramMb}`, each a non-negative integer and
optional, at most 10000, 100000 and 1073741824 (`400` above); an empty body removes it; `ADMIN_PROJECT_UPDATE`). It is a document of its own:
`PUT /api/v1/admin/project/{id}/quota` refuses the keys `functions`, `functionVcpus`, `functionRamMb` and
`functionQuota` (`400`), because a key there that is not a sandbox key turns the project's quota into a Proxmox
quota in which every absent key is unlimited. Any other key that is not a quota key, a misspelt one too, is also a `400`
and nothing is saved. A save of a sandbox provider with
`config.sandbox.functions.enabled: true` is accepted only through the functions gate, whatever its status: the
job scheduler on, a sealing key, a `sandbox-proxy` of the provider that reported to this portal in the last 90
seconds (asked at the save that switches the block on), billing not the external provider; otherwise `409`
naming the row. `POST /api/v1/admin/service/{id}/sandbox/release-check` lists the rows (`function-scheduler`,
`function-sealing-key`, `function-proxy`, `function-billing`, and the warning `function-price`) after the
provider's release gates, where the provider holds a function wake token or has the block on
([managed-functions.md](managed-functions.md#switching-functions-on)).

GitHub Builds: where the operator [has activated them](github-app-registration.md#activate-builds) for the project, a
function create or `PATCH` takes `source` in place of `image`
([its fields](github-app-registration.md#queue-a-function-from-a-branch)). Omitting `source.buildMethod` keeps
Dockerfile builds, with `Dockerfile` as the default path. To opt in to Buildpacks, set `source.buildMethod` to
`buildpacks` and omit `source.dockerfile` entirely. The effective `command` and `args` must be empty; on `PATCH`,
send empty arrays for any existing overrides. The current image keeps its overrides until the Buildpacks image
successfully takes over. No repository files are inspected when saving a source.

`GET /api/v1/project/{id}/service` includes `functions.buildpacks: true` only on an eligible attached sandbox and
only for callers with cloud resource read permission. A Buildpacks source save or `POST /functions/{fn}/builds`
for a saved Buildpacks source returns `409` with `Buildpacks are not available at this location.` when the location
no longer offers the method. A successful build request returns `data.requested: true` and schedules a poll, not an
inline build. Function source views and build history retain `buildMethod: "buildpacks"` after site opt-out.

`GET
/api/v1/project/{id}/github/branches?linkId=<installation id>&repositoryId=<repository id>` lists the branches a source can
name: `200` with `data.branches`, an array of names. Both parameters are required and come from
`GET /api/v1/project/{id}/github?purpose=builds`. The route needs a customer session with
`project:cloud_resource:manage` (`403` without it); project tokens, service accounts and personal API tokens cannot call
it. It answers `404` where builds are off for the project, `400` for a repository outside the project's selection, before
GitHub is asked, and `502` when GitHub does not give the list or the repository has too many branches.

<a id="coding-tasks"></a>

Coding tasks: where the operator [has switched them on](configuration.md#coding-tasks) for the project, an agent
works on a repository of the customer in a disposable sandbox. Everywhere else each route answers `404`. `GET /api/v1/init/{projectId}` has
`menu.codingTasks: true` when the caller can start one: coding tasks are on, the caller has `project:cloud_resource:manage`, and
the project has a live sandbox provider. Every route, a read too, needs that permission and a person: a session or a personal
access token. Project tokens, service accounts and SigV4 are refused. Answers carry `Cache-Control: no-store`, and an unknown
field in a body is a `400`; the stop and the two deletes take no body. The lists take `limit` and `offset`. Base:
`/api/v1/project/{id}/coding`.

| Route | Body and answer |
|---|---|
| `GET /options` | `agents` (`id`, `title`, `keyKinds`, `modelRequired`, and `modelFixed: true` for one that takes no `model`), `keyKinds` (`id`, `title`, `help`), `places` (live sandbox providers: `serviceId`, `name`, `agents`), `repositories` (the connected ones: `id`, `fullName`, `defaultBranch`, `private`), `cpu`, `memoryGiB`, `minutes` (`min`, `max`, `default`) |
| `GET /keys`, `POST /keys` | `{name, kind, value}` saves an API key of a model vendor, at most 20 for a project. Answers have `id`, `name`, `kind` and `createdAt`, never the value. A sign-in token (`sk-ant-oat…`) is a `400`: make an API key at the vendor |
| `DELETE /keys/{key}` | Deletes it here; end the key at the vendor too. `409` while an unfinished turn uses it: wait for its end, or stop it |
| `GET /tasks` | The tasks, newest first, without `base` and `messages` |
| `POST /tasks` | `{serviceId?, repositoryId, branch, agent, model?, keyId, minutes?, text}` and a required `Idempotency-Key` header; answers the task |
| `GET /tasks/{task}` | The task with `base` (absent until the first turn has read it) and `messages` (`turn`, `from`: `person` or `agent`, `text`, `at`), and after a failed turn `error`, the end of the agent's error output without the model key |
| `POST /tasks/{task}/messages` | `{turn, text, keyId?}` starts the next turn. `409` when `turn` is not the present one, while the agent works, while the last sandbox is still being removed, or after 100 turns |
| `POST /tasks/{task}/stop` | Stops the turn, a queued one at once. Repeating it changes nothing |
| `GET /tasks/{task}/change` | The saved `turn`, `digest`, `base` commit, complete `patch`, `files` (`path`, `status`, `added`, `deleted`), `warnings` (`code`, `path`, `line`), `canPublish` and `why`. `404` before a change is saved. Send `Accept-Encoding: gzip` for compression. |
| `POST /tasks/{task}/draft` | `{digest, title}` publishes the reviewed change and returns the task with `pull` (`number`, `url`, `branch`). The title is also the commit message: one nonblank line of 1 to 200 characters, no control characters. |
| `DELETE /tasks/{task}` | Deletes the task and its texts. While a turn or its sandbox is left it asks for the stop, which the audit log has as `CODING_TASK_STOP`, and answers `409`: delete again in a moment |

A task is `queued`, `starting`, `working` or `saving`, and then `ready`, `failed`, `stopped` or `published`; `reason` is
the code of why a turn failed or was stopped. A `published` task takes no message (`409`). `text` is 1 to 32768 bytes of
UTF-8 and `minutes` 10 to 60 (30 when absent); a task shows fewer for a turn that the provider's sandbox timeout cut short. `serviceId` is needed only when several places offer the agent. For
`opencode` the `model` is `provider/model`, and the provider must be the kind of the key. For `dsh`, omit `model`:
it uses its default and rejects a nonempty value with `400`. A project has at most 50 tasks and 2 unfinished turns;
one more is a `409`. A suspended project cannot start a turn or save a key, but its tasks and keys
can still be read and deleted. Each turn orders a new sandbox: where the operator has closed `sandbox` under
[New resources](#new-resources), a start and a message are a `403`, and what is there can still be read, stopped and deleted. The same `Idempotency-Key` with the same body answers the task of the first request and
`Idempotency-Replayed: true` for as long as the task exists; with another body it is a `409`.

**Review and publish.** The patch is a UTF-8 Git diff (up to 4 MiB and 200 files) against the task's fixed base. A failed
or stopped turn can leave the previous change in place. Check `change.turn`, not just the task's turn. Warnings flag a
possible `credential`, a `hidden` character or a `workflow` file; `more` means the list stopped after 100. Line numbers
refer to the new file; zero means the file itself. Warnings are not a guarantee that the patch is safe. When
`canPublish` is false, `why` is `empty`, `workflow`, `running`, `published` or `suspended`. Save the patch locally if
it touches `.github/workflows`: the portal cannot publish it. `canPublish` does not contact GitHub. Publication returns
`409` if a file exceeds 4 MiB before or after the change, distinct files to upload exceed 64 MiB in total, or the portal
cannot read the full directory listing within its limits. The 64 MiB includes unchanged bytes within each file and counts
identical contents only once. Download the patch from `GET /tasks/{task}/change` instead.

Submit only the digest from the review, not the patch. A different change returns `409`: read it again. A push to
`proxcloud/{task}` can trigger CI. Nothing is merged. If the base branch has moved, `pull.baseMoved` is true and the
commit still uses the reviewed base. Where GitHub does not offer drafts, `pull.number` is zero and `pull.url` compares
the new branch to the base. Otherwise the URL opens the draft.

Closing the browser does not cancel publication. Each API replica admits two draft requests at a time for up to five
minutes each. Further requests get `503` with `Retry-After`. The first attempt sets `publishing` only just before
creating the branch. If a new turn starts or the task is deleted during preparation, the portal does not create the
branch. While `publishing` is true, messages and deletion return `409`.

Retry the same digest and title after a lost reply, a `409` saying publication is in progress or a `503` (respect
`Retry-After`). A different title returns `409` with the saved title in `errors.details.title`. If a retry after 15
minutes confirms a definitive refusal, such as a lost repository connection or a file over the size limit, you can
send a message or delete the task again. The same change keeps its title even then, so that a later retry finds a branch
that GitHub made although its reply was lost or it refused the pull request; only when GitHub confirmed that there is no
branch is the title free. A taken branch name or a temporary error does not release the task.

Example in Bash with `curl`, `jq` and a full-scope personal access token in `TOKEN`. Set `API` to the API origin and
`PROJECT` to the project ID. Use a connected repository with a `main` branch and a saved vendor API key. From
`GET /options` choose a `SERVICE`, `REPOSITORY` ID and `AGENT` ID with `modelRequired: false`; from `GET /keys` choose
a compatible `KEY` ID. Reuse `START` and the same body if the start needs a retry.

```bash
set -euo pipefail
base="$API/api/v1/project/$PROJECT/coding"
api() {
  printf 'Authorization: Bearer %s\n' "$TOKEN" |
    curl --fail-with-body -sS --compressed -H @- -H 'Content-Type: application/json' "$@"
}
api "$base/options" | jq .data
api "$base/keys" | jq .data
START=$(uuidgen)
request=$(jq -n --arg service "$SERVICE" --argjson repo "$REPOSITORY" --arg agent "$AGENT" --arg key "$KEY" \
  '{serviceId:$service, repositoryId:$repo, branch:"main", agent:$agent, keyId:$key,
    text:"Add a short usage example to README.md"}')
id=$(api -H "Idempotency-Key: $START" -d "$request" "$base/tasks" | jq -er .data.id)
task="$base/tasks/$id"
while :; do
  state=$(api "$task" | jq -er .data.state)
  case "$state" in queued|starting|working|saving) sleep 4 ;; *) break ;; esac
done
review=$(api "$task/change")
printf '%s' "$review" | jq '.data | {turn,base,files,warnings,canPublish,why}'
printf '%s' "$review" | jq -j .data.patch | less
digest=$(printf '%s' "$review" | jq -er '.data | select(.canPublish) | .digest')
read -r -p 'Publish this change on GitHub? Type yes: ' approval
if [[ $approval == yes ]]; then
  draft=$(jq -n --arg digest "$digest" '{digest:$digest,title:"Add a usage example"}')
  api -d "$draft" "$task/draft" | jq .data.pull
fi
```

For projects offered [coding task repository linking](github-app-registration.md#offer-repository-selection-for-coding-tasks),
`POST /api/v1/project/{id}/github/connect` accepts `{"purpose":"agents","installed":true}`. Omit `installed` to start
installation instead of connecting an existing installation. `POST /api/v1/github/callback` selects the purpose from the
signed `state`: `{code,state}` returns `data.installations` and `{state,repositoryIds}` replaces the selection and returns
`data.saved: true`. Both responses include `data.projectId` and `data.purpose: "agents"`. Read the saved selection at
`GET /api/v1/project/{id}/github?purpose=agents` (`data.purpose` and `data.installations`), and list its branches at
`GET /api/v1/project/{id}/github/branches?purpose=agents&linkId=<installation id>&repositoryId=<repository id>`.
All four operations require a signed-in customer session with `project:cloud_resource:manage`; API tokens, service
accounts and SigV4 cannot call them. They return `404` where agents linking is off. Builds and runners grants are separate.

`sandbox-proxy` calls two routes with the provider's function wake token (`secret.functionWakeToken`, a bearer;
no user credential): `POST /api/v1/internal/functions/{functionID}/wake` (`200 {functionID, instances}`, `401`,
`404`, `403`, `409`, `429`, `503`) and `POST /api/v1/internal/functions/activity` (`{ids, every, replica,
partial, load}`, `204`). They are not for tenants or operators
([managed-functions.md](managed-functions.md#the-two-routes-sandbox-proxy-calls)). Only a platform run stores that
token: `POST /api/v1/admin/service` and `PUT /api/v1/admin/service/{id}` answer `400` to a body whose `secret`
carries `functionWakeToken`, with any value, and store nothing; an apply started with `rotateFunctionWakeToken`
replaces it. The same holds for `functionPublicWakeToken`, the public `sandbox-proxy`'s bearer on both routes,
which they take for functions served on the public address only (`403` "the function is not public" otherwise,
also for a report that names another function). A provider save with a `config.sandbox.functions.public` block
that names `*`, `all` or a blank project, or a negative rate limit or one above 100000 (0 is the default), answers
`400`, with the block on or off; a save that takes a public endpoint away strips the mark of the functions concerned
at once. `config.sandbox.functions.publicEdge` is written by a platform run only: a create that carries it, and a save
that changes it, answer `409`. Where it is set, a save that switches the public block on or adds a project answers
`409` while the public proxy is not ready, and `DELETE` and a save that moves the provider to another cluster answer
`409` while public access is on or a custom function domain is left. Such a move removes `publicEdge`. A save that
leaves public access on also answers `409` when another save changed that access after it read the provider
([managed-functions.md](managed-functions.md#switching-public-access-on)).

<a id="container-registry-tokens"></a>

Container registry tokens: `GET` and `POST {name, push, expiresAt?}` on `/api/v1/project/{id}/registry/tokens`, and
`DELETE /api/v1/project/{id}/registry/tokens/{tokenId}`, all with `project:cloud_resource:api_access`, held
[without an access grant](#access-grant-routes). A token is the
password of `docker login`; the user name can be anything. `POST` answers `{id, token, projectId, registryId, kind, name, hint, push,
sub, createdAt, expiresAt}` and is the only answer with the token in it: a `pcr_` token is stored as its SHA-256 (`id`,
which `DELETE` takes, never the token). `registryId` names the provider at issue and is absent on older tokens.
`sub` is the member who made it. Where his organization [requires SSO](auth.md#container-registry-logins)
of him the token is refused, as an API token of his is. `expiresAt` is absent when the token has no end.
It needs a `name` of 1 to 100 characters, refuses a key it does not know and an `expiresAt` that is over (`400`), a
suspended project, one that is being deleted and a registry the operator disabled (`409`), and a project without a
container registry (`404`). `GET` lists the same fields without `token`, and `lastUsedAt`; it works without a registry
too, and leaves out the logins of the platform's own builds. `DELETE` of an unknown id is a `404`. Until the
operator has switched the registry on ([managed-services.md](managed-services.md#container-registry)) and the project is attached
to its provider, no token can be made and the token service refuses every login.

When the project has several registries, writes must name one with `x-service-id` or `?serviceId=`, or send
`?location=` to select a location. Without a choice the request returns `400`. A disabled registry still counts.
For `POST /registry/tokens` and `POST /registry/cluster-access`, a location must select exactly one registry;
if more than one matches, name the registry. For `DELETE /registry/tokens/{tokenId}`, the token ID still
selects the login. To revoke a token from a detached registry, name that registry by ID. The same rules apply to
service account registry tokens. Each member and each service account may hold up to 50 unexpired registry logins
per project, across all its registries. Logins without an expiry count. At the limit, issuance returns `409`;
existing logins still work and can be listed or revoked. Build and managed cluster logins do not count.

Managed cluster attachments use `project:cloud_resource:manage` and select the registry as above. `clusterId` is the ID of a
managed Kubernetes cloud-resource row in the same project (not the external ID). Under `/api/v1/project/{id}/registry`:

| Route | Result |
|---|---|
| `GET /attachments` | Rows with `clusterId`, `clusterName`, `scope`, `namespaces`, `state`, `readyNodes`, `totalNodes`, `lastUsedAt?`. Last use is a recorded identity credential exchange, not proof that an image was downloaded. |
| `PUT /attachments/{clusterId}` | `{scope: "cluster"}` for all current and future namespaces or `{scope: "namespaces", namespaces: [...]}` for 1–100 DNS-label names. Idempotent; names need not exist, and the tenant API need not be reachable. Returns `{attached: true}`. |
| `DELETE /attachments/{clusterId}` | Idempotently revokes identity access on an owned cluster. Returns `{attached: false}`; existing Secrets and running pods are unchanged. |
| `GET /attachments/{clusterId}/namespaces` | Current namespace names for the picker, `409` if the cluster does not answer. |
| `POST /attachments/{clusterId}/repair` | Reapplies the identity audience RBAC objects on a compatible, previously attached cluster. Returns `{repaired: true}`. |

States are `ready`, `waitingForNodes`, `needsUpdate` (the chart does not configure this registry), `tooOld`, `ruleMissing`, and
`unreachable`. Worker counts describe the nodes observed by the portal when it could check them; `readyNodes` are the Ready ones that
were set up for this registry, so after another registry is added the workers count again once they are replaced. No attachment creates a token,
patches a ServiceAccount, or changes a node. Cloud resource IDs outside the project return `404`.

Legacy pull Secret: `POST /api/v1/project/{id}/registry/cluster-access` `{clusterId, namespace}`, with
`project:cloud_resource:manage`, gives one namespace of the project's Kubernetes cluster a pull login. `clusterId` is the `id`
of the cluster's cloud resource. The portal makes a pull-only token of the kind `cluster` and writes it into the cluster as the
Secret `proxcloud-registry` (`kubernetes.io/dockerconfigjson`, for `<registry host>/<project id>` only), which a pod names in
`imagePullSecrets`. The answer is `{namespace, secretName, tokenId, tokenName}`, never the token. The token is in the list
above as `<cluster name> / <namespace>`, with the cluster's external id as `refId`, its provider as `serviceId` and the
`namespace`; `DELETE` ends it. Two clusters can have one name: `refId` tells them apart. It hangs on no member and ends with
the cluster.

- Any cluster in the project can pull. Match its `serviceId` to the `id` in `GET /api/v1/project/{id}/service` for its
  `location`, even if the provider no longer offers new clusters.
- `x-service-id` chooses the registry. A second call for the same namespace and registry replaces its token and revokes
  the old one, including in copies of the Secret. Other registry logins, labels and annotations stay in place.
  With several registries, if the portal cannot tell which registry an older login belongs to, it returns `409` without
  changing the Secret or tokens. Revoke the old token before trying again.
- One request per cluster at a time: a second one is refused with `409` while the first runs. Give several namespaces their
  login one after the other.
- `404`: a cluster that is not the project's, or a project without a container registry. `400`: not the name of a namespace.
- `409`, with the reason: the namespace does not exist (the portal makes none), a Secret of that name is there that the portal
  did not make (it is left as it is), the cluster refused the Secret or does not answer the portal, the Secret was changed at
  the same moment, the cluster was deleted or the new token revoked meanwhile, a suspended project, a disabled registry. No
  new token is left behind, with one exception: when the cluster's answer to the write was lost, the new and the old token
  both work until the next call for the namespace.
- `503`, with what was done and what was not: a token that should have ended could not be deleted, after three tries. Either
  the Secret has the new login and the one before still works, or the cluster refused the Secret and the login made for it is
  still in the list. The next call for the namespace that succeeds ends it, and so does `DELETE`.

What a project has in the registry. Every route is a `404` with "This project has no container registry" for a project that
is attached to none, and answers `503` while the registry does not answer (`GET .../registry` says so in `state`):

| Route on `/api/v1/project/{id}` | Right | Answer |
|---|---|---|
| `GET /registry` | `project:cloud_resource:read` | `{host, prefix, state, usedBytes, measuredAt?, quotaGiB, functions, mirrors?}`. `functions`: the project's functions can run its images. `mirrors`: mirrors are switched on, or the project still has one to remove. An image is `<host>/<prefix>/<repository>:<tag>`. `state` is `READY` or `UNAVAILABLE`, asked at each call. `usedBytes` is the last measurement, at most about 10 minutes old while the registry answers and the job scheduler runs. Without `measuredAt` the portal has no count yet and `0` is no figure: the project has stored nothing, the first count after its first push is still to come, the job could not read the registry, or the scheduler is off. The quota holds all the same, as the registry counts for itself |
| `GET /registry/repositories?after=&limit=` | the same | The names without the prefix, sorted; `limit` 50, 200 at most: `{"data":["app"],"paging":{…}}`. `paging.nextMarker` is the `after` of the next page and `paging.total` counts all. Repository names can be up to 10 seconds stale |
| `GET /registry/tags?repository=` | the same | Every tag of one repository: `{name, digest, sizeBytes, createdAt, usedBy?, pushedAt?, firstSeen?, lastPulledAt?, pullsSince?}`. `sizeBytes` adds up the configuration and layers of every platform, a shared layer once; `createdAt` is the date in the image, not that of the push. Either is `null` when the image does not say. `usedBy` names the project's functions that need the image |
| `GET /registry/image-report?repository=&digest=` | the same | `{repository, digest, status, reportedAt?, counts?}` for one exact digest. `CURRENT` or `STALE` (older than 24 hours) includes the exported counts. `MISSING` has no counts: no report claim is connected or no file matches. Invalid or unreadable exports return `503`. This read never starts a scan. |
| `DELETE /registry/tags?repository=&tag=` | `project:cloud_resource:manage` | `{imageDeleted, cleanupPending}`, below. Deletes the tag, and the image with everything inside it when no other tag names it. `400` if several registries match or if several are attached and neither `x-service-id` (or `?serviceId=`) nor `?location=` is given. Disabled registries count. `409` with the name of a function that needs the image (`usedBy`), also when another tag names it too, and when the deletion of the project has begun. `403` for what the platform writes: `functions/` and tags that begin with `proxcloud-`. `404` for a repository or a tag that is not there |

The usage job checks for activity every five minutes. Refresh the registry page to see updates. Dates use the database clock at collection, not the date inside the image.

- `pushedAt` is the last recorded push of this tag, including a push of the same image. With `firstSeen: true`, the push date is unknown. The date is when the portal first saw the tag. A new or moved tag can have no date until the next poll. If the registry restarts or loses activity records, the portal hides earlier push dates until it records a new push, even if the digest has not changed.
- `lastPulledAt` is the last recorded manifest read (GET or HEAD) of the image or a part of it in this repository, by tag or digest. The portal records pulls at most once an hour per manifest digest. The portal's own reads do not count. An absent date does not prove the image is unused.
- `pullsSince` starts again after a registry restart or lost notes. Earlier records may be incomplete. Without a successful report in the last ten minutes, or if the registry reports no support, the list omits the activity fields and the page shows `createdAt` instead.

What the answer of the `DELETE` says, once the tag is gone:

| `imageDeleted` | `cleanupPending` | Meaning |
|---|---|---|
| `true` | `false` | The image is deleted |
| `false` | `false` | The image stays: another tag names it, it is a part of another multi-platform image, or a function came to need it meanwhile |
| `false` | `true` | The registry failed after the tag was deleted. The image can still be pulled by its digest. A job of the job scheduler tries again every 5 minutes until it is deleted, unless it has a tag again or a function needs it by then. While the scheduler is off nothing tries again, and the image goes with the registry's own clean-up: an image without a tag goes once its push is more than 7 days ago |
| `true` | `true` | The image is deleted, and the registry failed on one that was inside it, or on a signature or SBOM attached to it. It goes in the same two ways |

- A function needs the image of every deployment it keeps, the last 10: what it runs, and what it can be rolled back to. A
  tag of such an image can be deleted once the function was deployed until the image left the last 10, or once the function
  is deleted. An image with more than 100 images inside it is a `409` as long as a function names any image of that repository by
  its digest: the portal does not look through more.
- Signatures, SBOMs and other artifacts attached to a deleted image (manifests with it as their `subject`) go with it, unless they
  have a tag of their own.
- An image inside a multi-platform image goes with it, unless it has a tag of its own or belongs to another image too.
- The space comes back with the registry's clean-up, within about an hour.
- A push to the repository during a delete may have to be repeated. A multi-platform push that shares an image with the
  deleted one can also succeed and lack that image: `docker` does not send what it found in the registry a moment before.
  With `cleanupPending` this holds until the image is gone. Pushing again brings the image back.
- The portal does not know which clusters or servers use an image. The list of access tokens names the clusters that got a
  login from the portal, not what they pull with it.

The bill is in [billing.md](billing.md#resource-types--billable-attributes) (`registry`).

Life cycle rules and mirrors, under `/api/v1/project/{id}/registry` with the selection rules above; every route is a `404`
for a project without a container registry, and a route that must read the registry answers `503` while it does not answer.
Rules are off until the first save, except that adding a mirror saves a default rule for it (remove cached tags not pulled
for 7 days), which `PUT /registry/lifecycle` can change or remove. The first run starts an hour after a change and runs
daily after that, tags only.

| Route on `/api/v1/project/{id}` | Right | Answer |
|---|---|---|
| `GET /registry/lifecycle` | `project:cloud_resource:read` | `{projectId, serviceId, document, revision, nextRunAt?, runId?, historySince?, lastRun?}`. An empty document is off. `document` has `policies` (up to 20, each `{repositories, protect?, rules?}`, the first matching policy wins) and `mirrors` keyed by mirror host with the same shape but no `repositories`. A rule is `{tags, olderThanDays?, notPulledDays?, keepNewest?}`; at most 10 rules and 20 protected patterns per policy, at most four `*` per pattern, days 1–3650, `keepNewest` 1–10000. `historySince` is where pull history starts after a gap |
| `PUT /registry/lifecycle` | `project:cloud_resource:manage` | Body `{document, revision}`, `revision` the current one (`0` while nothing is saved); `409` when it changed meanwhile. Replaces the rules, cancels an unfinished run and answers the saved settings. A change schedules the next run an hour out |
| `POST /registry/lifecycle/preview` | `project:cloud_resource:read` | Body `{document}`. Answers `{lines, kept, held}` with `paging` over the tags that would go now; `kept` and `held` count by reason across every page. Refuses with `409` when a tag changed or disappeared since the last activity report |
| `GET /registry/lifecycle/runs` | `project:cloud_resource:read` | Runs of the last 30 days, newest first, with `paging` |
| `GET /registry/lifecycle/runs/{run}` | `project:cloud_resource:read` | `{run, lines}` with `paging` over the run's tags and their outcome |
| `GET /registry/mirrors` | `project:cloud_resource:read` | `{settings, mirrors}`: the operator's allowlist (`enabled`, `hosts`, `anyPublic`, `anonymous`, `max`) and each mirror of the project without its login: `{host, username?, updatedAt, state, checkedAt?, last429?, retryAt?, limit?, remaining?}` |
| `PUT /registry/mirrors/{host}` | `project:cloud_resource:manage` | `{testImage?, username?, password?, anonymous}`. The host must be on the allowlist and not the registry itself; `registry.k8s.io` works only with `anonymous: true`; anonymous needs no login, otherwise a test image (`repository:tag` without host) plus a read-only login are required. Answers the mirror view; the password is stored sealed and never returned. Creating a mirror also saves the default rule above under `document.mirrors`, which raises the life cycle `revision`, cancels an unfinished run and schedules the next one an hour out; a later `PUT` of the same mirror leaves the rules alone. `409` at the allowlist maximum or while a mirror is being removed |
| `DELETE /registry/mirrors/{host}?confirm={host}` | `project:cloud_resource:manage` | Stops new copies and schedules removal of the cached tags after outstanding passes expire. Idempotent; `409` while a deployment or import still needs the mirror |

The image report read is in the table above with `GET /registry`.

The registry's token service is `GET /api/v1/internal/registry/token?service=<registry host>&scope=repository:<project
id>/<name>:pull,push`, the token authentication of the distribution project, called by the registry's clients and not by
tenants or operators. The login is in the Basic header; no session is needed. It answers `{token, access_token,
expires_in, issued_at}`, or `{errors: [{code, message}]}`, whose message `docker` prints (the `405` has the shape of the
other routes):

| Status | When |
|---|---|
| `200` | The part of the scopes that is granted. A refused pull beside a granted push is left out. Without a scope (`docker login`) nothing is granted and the login is proved |
| `400` | `service` is not the host of a registry of this platform |
| `401` | No login, or an unknown, revoked or expired one, or one of a deleted function |
| `403` | A push that was asked for is refused, or nothing is granted: a pull-only token, another project's repository, a push to `<project id>/functions` or below it, where only the platform's builds write, a push to a suspended project or a disabled registry, a member who lost access to the project, a project that is being deleted or is not attached to the registry |
| `405` | A `POST`, which containerd sends first before it falls back to `GET`, and every other method except `OPTIONS` (a CORS preflight, answered with `204` like on every route) |
| `503` | The database or the provider's keys cannot be read, or two providers have the same host. The client may try again |

[auth.md](auth.md#container-registry-logins) says what the answer holds and how long.

Cloud service selection: the project cloud routes (`/project/{id}/cloud`, its
actions and deletes, `quota-usage`, `gpu-capacity`, `public-networks`, the S3
key routes) run against the service named by the `x-service-id` header, else `?serviceId=`.
That service has one region: `x-region-id` does not choose another one. Only the
restore of a database checks the header and answers `400` when it is not the
region of the source database. A named service the project is not attached
to is refused with `400 Project is not attached to service <id>` before any
provider is called. A provider registered after a project was created is not
attached to it until an operator attaches it (admin project page → Cloud
services → Attach provider). Without a named service the call goes to the
project's Proxmox service, else its first attached one. A `serviceId` parameter
that is sent without a value is not "no named service": it is refused with
`400 serviceId must not be empty`, a DNS zone's create, delete and actions
included. Two groups of routes pick their service themselves: the S3 key routes
still take an empty `serviceId` for none and use the project's object store, and
the `dns-ownership` routes, which always need a named service, answer
`404 DNS service not found on this project`.

`GET /api/v1/project/{id}/gpu-capacity` answers `{visible, region, capacity, warnings}`; `capacity` is empty while the operator does
not show it to the project. Per GPU model it has `available` and `total`, `maxPerServer` (the most one new server can get) and
`maxOnOneSocket` (the same with `gpuSameSocket`). These are the cards for servers. A model with cards set apart for Kubernetes
nodes also has `kubernetes: {available, total, maxPerServer}` (from v0.19.0), where `maxPerServer` is the most one node can get. Cards
held for nodes that are not made yet are not `available`, and `inUse` counts them. While the clusters cannot be read none is `available`
there, and `warnings` says so. A
model that only Kubernetes nodes have answers 0 for servers. `LIST_FLAVORS` says for a flavor with a GPU what can get it,
`data.gpuFor`: `server`, `kubernetes`, both or none (from v0.19.0; never `kubernetes` for a model whose name does not begin with
`nvidia-`, which no node group gets). On a site with several Proxmox providers, `LIST_FLAVORS` skips GPU sizes without a mapping
on the selected provider. For a resize, pass the server's resource ID in `data.resizeServerId` to list active sizes with the same
GPU model and count, even if the mapping is gone. The server must belong to this project and provider.

The operator's view is `GET /api/v1/admin/service/{id}/gpu-info`
(`admin:service:read`): `cards` has every card for servers, `kubernetes` the others, per Proxmox node and mapping: `{node,
mapping, model, addresses, total, inUse, free, holders: [{vmid, name}], problems}`. `free` is 0 there while the mapping has a problem
that only the operator can mend on that node
([Cards for Kubernetes nodes](../web/admin/src/docs/content/platform-admin/cloud/connect-a-cloud.md#cards-for-kubernetes-nodes)).

`GET /api/v1/project/{id}/resource-types` lists the project's locations, one per service and region, each with the
`resourceTypes` it can create. The location of a managed Kubernetes service also has `computeServiceId` (from v0.18.0): the
Proxmox service that gets the workers of a new cluster, whose flavors, quota and networks the create uses. It is absent when a
create of a `KUBERNETES_CLUSTER` is refused: with `400` when the project has no Proxmox service for the workers (also when the
Kubernetes service holds an address of a Proxmox that the project does not have), with `409` when
it has several and nothing says which one ([managed-k8s.md](managed-k8s.md#which-proxmox-a-cluster-is-on)).

On a Kubernetes provider (from v0.18.0) `POST /api/v1/admin/service` and `PUT /api/v1/admin/service/{id}` answer `400` when
`config.cluster.proxmoxServiceId` is anything but `""` or the id of a Proxmox provider. A `PUT` that leaves the key out or sends the
stored value keeps what is stored, unless it changes `config.cluster.pveApiUrl`: then the key becomes the Proxmox provider that has the
new address, or `""` when that cannot be told, and the answer has it. `configNotes` of `GET /api/v1/admin/service/{id}` says when
another Proxmox provider than the named one has the address, or none of several has it. It also says when the control planes of
customers' clusters can reach the site's private network ([managed-k8s.md](managed-k8s.md#where-a-control-plane-may-connect-to)).

On a Proxmox provider a `PUT /api/v1/admin/service/{id}` with `config.network` replaces the whole block. It answers `409` and
stores nothing when another save changed the block at the same time. Send `expectedCustomerGateway` (`true` or `false`, the
`config.network.customerGateway` you read, `false` when it is absent) to get `409` also when that setting changed since you read
it. Without `customerGateway` in the block the setting is off.

Opening a project: `POST /api/v1/project/{id}/init` provisions an ENABLED
project on its services, and enables a DISABLED one nothing holds any more.
It answers `200 {}` only when the project is up. A project it leaves as it is
answers `409` with the reason in `errors.details`. A create, and most actions
that change something, in a DISABLED project answer `409` without that reason.
Reads, stop, detaching a volume or a public network, and deleting a resource, a
snapshot, a backup, an object or a tag in the container registry still work;
deleting a DNS record or a security group rule does not. Call this route to enable the project if nothing holds it,
or to read why it stays down:

```json
{"errors": {"code": 409, "message": "This project is not active yet: …",
  "details": {"status": "DISABLED", "reason": "billing_profile_inactive", "billingProfileStatus": "NEW"}}}
```

| `reason` | Cause |
|----------|-------|
| `billing_profile_inactive` | The paying billing profile (the project's own, else the organization's) is not ACTIVE yet (NEW: billing details or a payment method missing). `billingProfileStatus` gives its status. |
| `billing_profile_suspended` | The paying billing profile is SUSPENDED (unpaid balance). |
| `billing_profile_missing` | No paying billing profile can be found. |
| `disabled_by_operator` | An operator disabled the project; only an operator enables it. |
| `scheduled_for_deletion` / `deletion_in_progress` / `deleted` | The project is on its way out. |
| `not_enabled` | Any other case where the project is not ENABLED. |

Managed Kubernetes status: a `KUBERNETES_CLUSTER` resource's `data.cluster` carries, next to `status`, two optional
fields that say why a cluster is not there yet. Both are absent on a settled cluster, and on an install whose
management-cluster RBAC predates them.

```json
{"cluster": {"status": "PROGRESSING",
  "attention": {"code": "control_plane_stalled", "since": "2026-11-17T09:12:00Z"},
  "node_groups": [{"name": "workers", "count": 2, "ready_replicas": 1, "phase": "ScalingUp",
    "progress": {"code": "not_joined", "since": "2026-11-17T09:20:00Z", "machines": 1, "attention": true,
      "machineNames": ["pc-c-1-workers-pve2-x7k2p-9d4tq"]}}]}}
```

`progress.machineNames` lists at most five machines of the group that need attention, by the name `REPLACE_MACHINE`
takes; it is absent when none does or none is made yet.

`progress.code` is one of `provider_access_refused`, `no_capacity`, `vm_create_failed`, `vm_create_retrying`,
`waiting_control_plane`, `creating_vm`, `starting_vm`, `not_joined`, `node_not_ready`, `provisioning`;
`attention.code` is `control_plane_stalled` or `provider_access_refused`. `attention: true` means no progress for a
bounded time or an error that is not retried; it clears by itself. `status` is unchanged by either.
`cluster.attention` carries control-plane and provider codes only. A worker that stalls is reported on
`node_groups[].progress.attention` and leaves `cluster.attention` absent, so a client that asks "does this cluster
need attention" reads both: `cluster.attention` is present, or any `node_groups[].progress.attention` is true.
Both are evaluated at a provider sync, which a list of the project's clusters and a read of one cluster also run:
with neither, and the default 15-minute sync, a flag can show up to one interval after its bound has passed. The
codes, their texts and the bounds: [managed-k8s.md](managed-k8s.md#provisioning-status-reason-and-needs-attention).

Managed Kubernetes placement: on a cluster whose chart is 0.1.13 or later, `node_groups[i].placement` (`{"pve1": 2,
"pve3": 1}`) says how many replicas of the group each Proxmox node runs. It is decided by the server at create,
`SET_NODE_GROUPS` and `UPGRADE`, and is never read from a request; neither is a node group's `imageId`, which is
ignored from v0.8.0 (the image comes from the provider's version matrix and the group's `imageVariant`). From v0.17.1
`SET_NODE_GROUPS` leaves a group whose `imageVariant` does not change on the image it runs, also when the provider names
another one for the version by then; added nodes and the repair of an image that never ran are the exceptions
([managed-k8s.md](managed-k8s.md#a-node-group-keeps-its-image)). The node
names are the ones `image_id` already carried. Create, `SET_NODE_GROUPS` and `UPGRADE` can answer `409` when the new
workers do not fit or the cluster's storage is on no node that holds the image, and `503` when Proxmox cannot be read:
[managed-k8s.md](managed-k8s.md#9-how-a-cluster-lands-on-proxmox).
A node group of `SET_NODE_GROUPS` has the shape of a node group at create: `rootVolumeGiB` may be left out when the
Kubernetes provider has a default root disk size (`config.cluster.rootVolumeGiB`), and a new group then gets the
larger of that default and the flavor's disk. A group that already runs keeps the root disk size it has when the
field is left out. Without a provider default a group without it answers `400`, at create too. The effective size
must be positive and worker root disks must total at most 8,589,934,591 GiB per cluster, counting autoscaled groups
at their maxima. A larger root disk needs storage headroom even if the worker count stays the same.
From v0.20.0 create and `SET_NODE_GROUPS` return `400` for an invalid label or taint, or if every group has a
`NoSchedule` or `NoExecute` taint. The group name and every `<cluster ID>-<group>-<image host>` label must fit in
63 characters. `UPGRADE` checks this limit against the new images too (`400`). See [labels and taints](managed-k8s.md#labels-and-taints-of-a-node-group).

`data.cluster.version` is the desired Kubernetes version. `data.cluster.cp_version`, when reported, is the live
control plane version without a leading `v`. `UPGRADE` returns `409` until the control plane has observed the
current generation and reports `Ready` on the desired version, or `503` if the portal cannot read it. Wait for
that version before requesting the next minor.

At API level 6, optionally send `data.expected.nodeGroups` as a copy of the resource row's
`data.cluster.node_groups` from the last read. The baseline uses the **read** keys (`flavor_id`,
`root_volume_gib`, `image_variant`); the requested replacement in `data.nodeGroups` still uses the
**write** keys (`flavorId`, `rootVolumeGiB`, `imageVariant`). For example:

```json
{"action":"SET_NODE_GROUPS","data":{
  "expected":{"nodeGroups":[{"name":"workers","flavor_id":"small","root_volume_gib":30,"count":2}]},
  "nodeGroups":[{"name":"workers","flavorId":"small","rootVolumeGiB":30,"count":3}]
}}
```

The server compares all group names, flavors, disk sizes, image variants, labels, taints and fixed counts or
autoscaling bounds with the live Application under its lock. The order of groups and taints, current replicas,
progress, placement, GPU details and platform-selected image IDs do not count as changes. An invalid baseline
(including `null`, an empty list, invalid or duplicate group names or missing sizing fields) returns `400`. A stale one returns
`409` without applying the replacement or pruning workers. Read again and review the new plan. Omitting
`expected` retains the unconditional behavior. Older API levels can ignore `expected`: check every replica first.

A group that `SET_NODE_GROUPS` leaves out is removed: from v0.14.1 the portal deletes its MachineDeployments after
the values change. The delete runs before the answer and does not change it: the answer is the same when the delete
fails. The MachineDeployment of a node that an edit or an `UPGRADE` takes out of a kept group's image is deleted
once the group has its `count` of ready workers on its other nodes: with the answer when it has them already, else
at a later services sync or read of the cluster, with no further request. Until then the old workers stay and serve, with no time limit. A worker is a server
of the project, and billed, until its VM is gone ([managed-k8s.md](managed-k8s.md#a-node-group-that-is-removed)).
From v0.15.0 a `SET_NODE_GROUPS` under a quota also reads the cluster's MachineDeployments: the workers of a group
that neither the cluster's row nor the request names count as the project's while the group's object stands, and
the edit answers `503 Quota usage is temporarily unavailable` when the management cluster cannot be read
([managed-k8s.md](managed-k8s.md#9-how-a-cluster-lands-on-proxmox), row Quota).
From v0.17.0 a cluster create and `SET_NODE_GROUPS` count what the sibling clusters of the same project on the same
Proxmox provider have asked for and no worker row holds yet (#1043): both read the sibling clusters' live values,
take the provider's place lock before their check and hold it until their values are written, so the next request
reads what the previous one asked for. While another change of a cluster of the provider holds that lock, the request
waits up to 30 s and then answers `409 Another change is being placed on this provider. Try again in a
moment.` Other writes under the same limits, and `quota-usage`, do not count this gap; the room an autoscaled cluster
may still grow into they do count, see below.
From v0.17.0 a node group autoscales with `{"name", "flavorId", "autoscale": true, "min": 1, "max": 5}`, at create and
in `SET_NODE_GROUPS`; `count` is then ignored, and `min` and `max` are ignored without `autoscale: true`. A group sent
without it gets the fixed size `count`. The row's `node_groups[]` answers `autoscale`, `min` and `max` for such a
group, `count` is its minimum, and `replicas` and `ready_replicas` are the live size: send `replicas` as `count` to
switch autoscaling off without removing a node. Every check of the group (15 workers per cluster, quota) counts it at
`max`, and the room between its workers and `max` counts as used for the project's other writes (servers, resizes,
volumes, images, restores, snapshots, block volumes of clusters) and is `reserved` in `quota-usage`. A `max` lowered
below the live size removes no node, so both checks count the nodes that still run above it, and the row names that
number as `most` until they are gone. The room for `max` is also held on the hosts, against every other server and
cluster: a create or an edit whose `max` does not fit is refused, and so is a server that would need the held room
(`409 No capacity available for this flavor ...`). Answers
([managed-k8s.md](managed-k8s.md#autoscaling-a-node-group)):

| HTTP | Text |
|---|---|
| 400 | `node group "x": min must be 1 or more` |
| 400 | `node group "x": max must be min or more` |
| 400 | `node group "x": autoscaling is not available on this provider` (its workers run on one shared placement) |
| 400 | `A cluster holds at most 15 workers, with each autoscaled group counted at its maximum` |
| 400 | `A cluster holds at most 15 workers, and this change would make it up to 29: a lower maximum removes no node at once. Wait until the nodes above it have left, or ask for fewer.` |
| 409 | `Autoscaling needs a newer platform version of this cluster. Apply the platform update on the cluster page, then turn it on.` |
| 409 | `Autoscaling needs a newer platform version than this provider offers. Contact the operator.` |
| 409 | `Node group "x": only 1 of 3 new workers fit for its maximum of 5 (flavor f: 2 vCPU, 4096 MB, 30 GiB disk). The room for the maximum is held from the start. Lower the maximum, choose a smaller flavor, or contact the operator.` |
| 409 | `Node group "x": this version's image is not on the Proxmox nodes of 10 of its workers. Moving them needs 10 free worker addresses and the cluster has 6. Every group counts at its maximum, and so do the nodes the workers leave. Reduce the groups and their maxima first, wait until a move that is under way has ended, or ask the operator to put the image on those nodes.` (`UPGRADE` too) |
| 409 | `A node group of this cluster autoscales, which needs platform version 0.2.0 or later. Give the group a fixed size first.` (`APPLY_PLATFORM_UPDATE`, where the operator went back to an older chart) |
| 503 | `proxmox cluster unavailable` (`max` is raised and the free room cannot be read) |
| 409 | `Another change is being placed on this provider. Try again in a moment.` (a cluster create or edit, a server create or `ENABLE_PROTECTION`: one placement at a time on a Proxmox provider, and this one waited 30 s) |
| 503 | `Free capacity cannot be checked right now. Try again in a moment.` (a server create on a site where a node group was ever set to autoscale, or ever had GPUs, while the management cluster does not answer) |

From v0.19.0 a node group can have NVIDIA GPUs: it is one whose `flavorId` names a flavor with a GPU for which `LIST_FLAVORS` answers
`gpuFor` with `kubernetes`. The portal picks the node image, so an `imageVariant` sent with it is ignored, and
`node_groups[]` answers `gpu_model` and `gpu_count` (per node). It counts in the GPU quota at its `count` or `max`. The add-on
`nvidiaDevicePlugin`, by which pods ask for a GPU, is on until the `addons` of a create or of `SET_ADDONS` have it as `false`; it is
installed only beside such a group. Refusals of a new group, or of more nodes; a group that exists is otherwise not judged again
([managed-k8s.md](managed-k8s.md#gpu-node-groups)):

| HTTP | Text |
|---|---|
| 403 | `New node groups with GPUs, and more nodes for one that is there, are not offered at this location.` (`config.notOffered` of the provider has `kubernetes-gpu`; a higher count or maximum of a group too) |
| 409 | `Node group "x" gets no nvidia-3090 GPUs: the operator of this site has not turned on the driver image for GeForce cards. Make a node group with another GPU model, or contact the operator.` (a higher count or maximum too; `config.nvidiaDriver.geforce` of the Proxmox provider) |
| 503 | `Node group "x": the hosts of the nvidia-3090 GPUs do not answer, so it cannot be checked whether they may be used. Try again later.` (only while GeForce cards are not turned on) |
| 409 | `Node groups with GPUs are not available on this Kubernetes service yet. Ask the operator to update its Proxmox provider for Cluster API to v0.9.2-pc.5 or later: an older one makes the nodes without their GPUs.` |
| 409 | `Node groups with GPUs are not turned on for this Kubernetes service. Ask the operator to set config.cluster.gpuNodeGroups.` |
| 409 | `Node groups with GPUs need a newer platform version of this cluster. Apply the platform update on the cluster page, then add the node group.` |
| 409 | `Node groups with GPUs need platform version 0.3.3, and this Kubernetes service offers 0.3.2. Contact the operator.` |
| 409 | `The node image with the NVIDIA driver for Kubernetes 1.36.3 is not ready on this site. Ask the operator to make it.` (`UPGRADE` of a cluster with such a group too) |
| 409 | `The node image with the NVIDIA driver that the operator chose for Kubernetes 1.36.3 cannot be used. Contact the operator.` (`UPGRADE` too) |
| 409 | `Node group "x": the node image with the NVIDIA driver for Kubernetes 1.36.3 is not on the Proxmox node pve2, where the group has its GPUs. Ask the operator to put it there.` (`UPGRADE`) |
| 409 | `Node group "x": this site has no nvidia-3090 GPUs for Kubernetes nodes. Choose another flavor, or ask the operator to set cards apart for them.` |
| 409 | `Node group "x": only 1 of 2 new workers can get their GPUs (1 x nvidia-3090 on one Proxmox node that has the node image with the driver). …` |
| 409 | `GPU quota exceeded for nvidia-3090: 2 in use, 1 requested, limit 2` |
| 409 | `Another request for GPUs in this project is being checked. Try again in a moment.` (a server with a GPU too; it waited 30 s) |
| 409 | `Node group "x": a node group cannot change its flavor from or to one with a GPU. Make a new node group, and remove this one when its work has moved.` |
| 409 | `The cluster's DNS and add-ons need a node group without GPUs: its GPU nodes only take pods that ask for a GPU. Keep one, or remove the GPU node groups too.` |
| 409 | `The operator must first let the portal give this cluster's Proxmox token the GPUs. The node groups were not changed, and trying again does not help until then.` |

From v0.17.0 `{"action": "SET_HA", "data": {"ha": true}}` gives an existing cluster three control plane replicas. It
answers `{"result": "UPDATING"}`, with a `warning` when the portal does not know how many members the shared etcd has.
There is no way back ([managed-k8s.md](managed-k8s.md#high-availability-of-the-control-plane)). Answers:

| HTTP | Text |
|---|---|
| 400 | `ha must be true: high availability cannot be turned off again` |
| 409 | `This cluster's control plane has three replicas already` |
| 409 | `High availability is not offered at this location yet: the store that its Kubernetes clusters share (etcd) does not have three members, so the API would still stop with one machine. Ask your platform operator.` (a create with `ha: true` too) |

From v0.18.0 `{"action": "SET_FIXED_NODES_ANNOUNCE", "data": {"enabled": true}}` lets only nodes of fixed node groups answer
for the addresses of the cluster's own MetalLB, `false` all nodes again. It is off until it is set
([managed-k8s.md](managed-k8s.md#autoscaling-a-node-group)). It answers `{"result": "UPDATING"}`. While it is on the
row has `fixed_nodes_announce: true` and `announcing_groups`, the groups whose nodes answer, empty while all do. Refusals:

| HTTP | Text |
|---|---|
| 400 | `enabled must be true or false` |
| 409 | `This choice needs a newer platform version of this cluster. Apply the platform update on the cluster page, then turn it on. Without one on offer, contact the operator.` (a cluster chart below 0.3.0) |

From v0.17.0 some actions of a managed database answer `409` and change nothing
([managed-dbaas.md](managed-dbaas.md#actions-a-database-does-not-take-now)):

| Action | When |
|---|---|
| `UPGRADE`, `SET_PARAMETERS` | an earlier change of the database is not applied yet; `SET_PARAMETERS` still takes the parameters that were applied last, which the refusal names (not on the MariaDB databases of the next row) |
| `UPGRADE` (v0.18.0) | the system image of the database is still being updated, or no primary instance runs on a database whose image was updated |
| `RESTART`, `RESIZE`, `SET_PARAMETERS` | a MariaDB database with several instances on which database chart 0.6.2 or later is not fully applied |
| `SET_BACKUP` (v0.18.0) | another schedule for a MariaDB database on a chart older than 0.6.4; the refusal names the one it has, with which the retention can change. Any change of its backups after the provider was given another store ([managed-dbaas.md](managed-dbaas.md#the-backups-of-a-mariadb-database)) |
| `POST /api/v1/admin/service/{id}/db-clusters/{clusterId}/bump-chart` to chart 0.7.0 or later (v0.18.0) | a MariaDB database with several instances on which none of the charts 0.6.2 to 0.6.4 is fully applied, or of which an instance is not ready or has a replication error. `POST .../db-clusters/bump-chart` for all moves the others and lists this one under `errors` |
| `SET_BACKUP` that turns backups on (v0.18.0) | a MariaDB database with several instances on chart 0.7.0 or later, of which one is not ready or has a replication error (`errors.details.reason` = `mariadb_not_ready`) |
| `RESTART`, `RESIZE`, `SET_PARAMETERS`, `RESIZE_STORAGE` and `bump-chart` (v0.18.0) | a MariaDB database with several instances and backups on chart 0.7.0 or later, of which a replica has an error and is not being repaired yet: about five minutes. Taken again once the repair has begun, unless a second replica has an error younger than that |
| `CREATE_BACKUP` (v0.18.0) | a MariaDB database on the platform's store with three backups that began in the last 24 hours, or while the backup asked for last is not completed (for an hour at most) |
| `CREATE_BACKUP` (v0.20.0) | a postgresql, ferretdb or mysql database whose backup asked for last is not completed (for an hour when it never began, for a day when it does not end) |
| the create of a database with `restoreFrom` (v0.20.0 names the reason) | the system image of the source PostgreSQL database is being changed, or its indexes are being rebuilt; the restore is possible when that is over |
| any change (v0.18.0 on every provider, before only with the platform's backup store) | the database changed while this one ran, by another request or, rarely, by ArgoCD writing its state; read the database again and repeat it |
| `MANAGE_ACCESS` with `expected` (v0.18.0) | the databases, the users or what they may use are not the ones in `expected` any more |
| `SCALE_REPLICAS` | more instances than the location has database machines, on a database that stays on a chart older than 0.6.2 ([managed-dbaas.md](managed-dbaas.md#several-instances-on-a-small-site)) |
| every action that changes the database | something else changed it at the same moment: `database or backup settings changed; refresh before trying again` |
| `RESIZE_STORAGE` (v0.18.0) | the disk of a postgresql or ferretdb database is full, and its volumes cannot grow (the storage class, or the location's access rules), cannot all be read, or are at the size asked for already |
| `RESIZE_STORAGE` (v0.18.0) | a mysql database on a database chart older than 0.6.4, whose volumes would not grow ([managed-dbaas.md](managed-dbaas.md#a-larger-disk-for-mysql)) |
| `RESIZE_STORAGE`, `SCALE_REPLICAS`, `SET_BACKUP` that turns backups on (v0.18.0) | a new version, chart or system image of a postgresql or ferretdb database with several instances is not applied yet (`errors.details.reason` = `version_waits`) |
| `RESET_PASSWORD`, `RESET_USER_PASSWORD` (v0.18.0) | an instance of a MariaDB database is not ready, another request is resetting the same password, or the location's access rules do not let the portal check a new password yet |
| `GET_CONNECTION_INFO` (v0.18.0) | a reset of the password of a MariaDB database is not over, so it is not known which one works. Ask again in a few minutes |
| `REBUILD_INSTANCE` (v0.18.0) | the instance is the primary, is not there, or nothing says that it cannot follow; the primary changes or is not ready; the location's access rules do not allow it yet |

**PostgreSQL query statistics** (v0.20). For a new empty PostgreSQL 18 cluster, send `data.queryStatistics: true` on
`DATABASE_CLUSTER` create if the provider's `databaseEngines.postgresql.queryStatisticsVersions` includes `"18"`.
The option requires database chart `0.7.5` or newer and is off by default. On an existing cluster use
[`SET_POSTGRESQL_OPTIONS`](#postgresql-startup-options); no other action changes it.
`data.database.query_statistics: true` reports the saved configuration, not live SQL readiness. Restores inherit the setting
from the source and reject incompatible charts. Do not set the option in a restore request. Wait until all API replicas are
on v0.20 before sending the field: earlier versions ignore it. CloudNativePG manages `pg_stat_statements` across connectable
databases; per-database extension actions do not enable or disable it.

**PostgreSQL runtime offers.** In the project service list, an open PostgreSQL offer can include
`databaseEngines.postgresql.runtimeOptions`, for example `{"18":{"pgaudit":"18.1","postgis":"3.7.1","pg_cron":"1.6"}}`.
Keys are engine versions, then extension names; values are SQL versions. An absent entry is not offered. This is the
[location catalog](managed-dbaas.md#postgresql-runtime-offers), not an installation or readiness report. It does not
change `queryStatisticsVersions`. Package images, paths and environment settings are not project inputs.
A restore takes the options that its source had at `targetTime`, with the same package images, and needs no field for it. It
answers `409` and creates nothing when they are not known for that time or when the location's database chart cannot start them.
Jobs of `pg_cron` are paused in the new database until somebody resumes them (`cronPaused` below). `UPGRADE` to a version without these options is `409`.

<a id="postgresql-startup-options"></a>
**PostgreSQL startup options.** `SET_POSTGRESQL_OPTIONS` on the project database action route
(`project:cloud_resource:manage`) changes the options of a running PostgreSQL 18 database. Name only what should change:

```json
{"action":"SET_POSTGRESQL_OPTIONS","data":{"options":{"queryStatistics":true,"pgaudit":true,"pg_cron":true},"cronDatabase":"app","confirm":true}}
```

| Field | Meaning |
|---|---|
| `options` | `queryStatistics`, `pgaudit`, `postgis` and `pg_cron`, each `true` or `false`. An option that is not named stays as it is. The location must offer pgAudit and the packages (`runtimeOptions`). |
| `cronDatabase` | The one logical database whose `pg_cron` jobs run, `app` when it is left out. It must exist. |
| `cronPaused` | `true` stops `pg_cron` from starting jobs, `false` resumes. No restart, no `confirm`. |
| `jobsReviewed` | Must be `true` to resume. Look at `cron.job` first: a restored database has the jobs of its source. |
| `confirm` | Must be `true` when the instances restart, which is every change except `cronPaused`. |

All changes of one request take one rolling restart. The answer is `result: "UPDATING"` with `restarts`, or
`result: "UNCHANGED", restarts: false` when everything is as asked for already. A malformed request, or one without a
needed `confirm` or `jobsReviewed`, is `400`. `409` changes nothing and says why:

- An option is not offered here, or the database is not on PostgreSQL 18, its standard-trixie image or database chart `0.8.0` (`0.7.5` for query statistics alone).
- An earlier change is not applied, an instance is not ready, or a backup runs.
- Backups are off, or none is completed yet for this PostgreSQL version.
- A logical database, `template1` included, still has the extension of a package that would go, or something depends on query
  statistics or pgAudit. The answer names them. Moving `pg_cron` to another `cronDatabase` counts as taking it out.
- The logical databases must be read for this, and the portal cannot reach the database.

An option that did not come up can be taken out while the database is not ready, and without a backup: send only that option
with `false`. The portal still looks into the logical databases. When no instance has started PostgreSQL it cannot, and then
only an option goes that no successful sync has had. The answer is `409` when the option was in use before, or when the
database was restored and has not been ready yet ([what the operator can do](managed-dbaas.md#an-option-that-does-not-come-up)).

Read `data.database.postgresql_options` on the database resource. It has an entry for each option that is on, with `status`:
`APPLYING`, `APPLIED` (every instance has it), `PAUSED` (`pg_cron` starts no jobs) or `FAILED` (the change was refused, or an
instance cannot get an image or stops each time it starts). Packages add `sql_version`, and `pg_cron` adds `database` and `paused`. A package is only
mounted: enable its extension in a logical database with `ENABLE_EXTENSION`. CloudNativePG creates the extensions of query
statistics and pgAudit itself.

**PostgreSQL extensions** (API level 5). Use `POST /api/v1/project/{id}/cloud/{resourceId}/action` on a running
PostgreSQL `DATABASE_CLUSTER`. All three actions require `project:cloud_resource:manage`. Each example is a separate request:

```json
{"action":"LIST_EXTENSIONS","data":{"database":"app"}}
```

```json
{"action":"ENABLE_EXTENSION","data":{"database":"app","name":"earthdistance","dependencies":["cube"]}}
```

```json
{"action":"DISABLE_EXTENSION","data":{"database":"app","name":"earthdistance"}}
```

`data.result` contains `databases` (non-template logical databases that accept connections and for which the current
login has `CONNECT`), `database` (the selected name) and
`extensions` for that database. Each entry has `name`, `description`, `defaultVersion`, `installedVersion` (empty if not
installed), `missing` (names of required extensions not yet installed) and, if no action is offered, `unavailable` (why).
The installed version is SQL catalog state, not a claim that a startup feature is running. An optional `runtimeNote`
explains this distinction for `pg_prewarm`. The per-database action offers `pg_prewarm` installation only for version 1.2 on the known stock PostgreSQL 18.7
standard-trixie image with all instances ready and an amd64 writer. It does not change automatic startup warming or update
existing installs. `pgaudit` and `pg_stat_statements` cannot be changed through per-database extension actions.
`postgis` and `pg_cron` can be enabled only while their option is `available`, and `pg_cron` only in its `cronDatabase`. Other
spatial extensions of the PostGIS image are not offered. Disabling an extension does not take its package out.

`data.result.options` has the state of each startup option that is on: `applying` until every instance has it, then
`available`, `paused`, or `unavailable` when the writer does not have the library, SQL version or `pg_cron` database that the
cluster asks for. It is left out when none is on.

An explicit `database` needs no connection to any other database. Only a list can omit `database`; it defaults to the
connection database, normally `app`, or `postgres` if that database is gone.

On an opted-in cluster, `data.result.queryStatistics` is `available` when the selected database has the expected native
statistics function, it is loaded on the writer, and the current login can use it; otherwise it is `unavailable`. This is
a metadata check, not a sample. The sampling action checks again and can still fail after a permission or writer change.

Use the exact names returned. Enable uses PostgreSQL's default version and schema, without updating existing installs.
Supply `dependencies` only for the missing names you approved. PostgreSQL installs those and the extension in one transaction.
Disable uses `RESTRICT` and leaves prerequisites installed. Removing an extension breaks application calls to its functions,
types and operators. Successful changes return a fresh list and write an audit event; `extensions` is
`null` when the change is made but the list could not be read again. The platform uses the cluster's
`postgres` login, or `app` for trusted extensions when there is no superuser login.

An unsupported engine or malformed request returns `400`, an unknown database or extension `404`. A `409` names a missing
prerequisite or dependent object, or explains why the cluster or extension is unavailable. `errors.details.reason` is
`extension_unavailable` with `name` when PostgreSQL reports `55000`. Subsequent lists for that database and login mark
the extension unavailable until the writer restarts. Changes take the same cluster lock as `UPGRADE`,
`RESTART` and `UPDATE_SYSTEM_IMAGE`; a concurrent change returns `409`. The lock wait in PostgreSQL is limited to two
seconds and each statement to eight. On `503` with reason `extensions_unreachable`, ask the operator to check Platform
addresses. Read the list before retrying: the connection may have failed after the change committed.

On an opted-in PostgreSQL 18 cluster, `{"action":"GET_QUERY_STATISTICS","data":{"database":"app"}}` requests a
read-only sample from the current writer. It requires `project:cloud_resource:manage` and an explicit logical database.
`data.result` contains `database`, `sampledAt`, and up to 10 `statements` ranked by `totalExecMs`. Each row contains
`queryId` and `calls` as exact decimal strings and `totalExecMs` and `meanExecMs` as numbers. The portal returns no
query text, role identifiers, or data from other logical databases. Counters are local to the writer and can change after
a restart, failover or reset. `409` means disabled, not ready, or not accessible with the existing database login;
`503` means the writer could not be sampled. An empty array means no eligible counters were visible at sampling time.

#### MariaDB startup plugins

On the existing project database action route (`POST /api/v1/project/{id}/cloud/{resourceId}/action`,
`project:cloud_resource:manage`), send the complete desired set and confirm the operator's rolling restart:

```json
{"action":"SET_MARIADB_PLUGINS","data":{"plugins":["locales","metadata_lock_info"],"confirm":true}}
```

The service catalog lists available profiles by engine version in `databaseEngines.mariadb.pluginProfiles`.
The field is omitted if the provider's chart or namespace placement explicitly excludes amd64.
The action is for MariaDB 11.8 on its pinned 11.8.10 amd64 image and database chart 0.8.0 or later only.
An omitted array, duplicate or unknown name, or missing confirmation returns `400`. An unsupported pin or
placement, unsafe restart or unfinished rollout returns `409` without changing the Application. An identical
request returns `result: "UNCHANGED", restarts: false`; a change returns `result: "UPDATING", restarts: true`.
An empty array removes all managed plugins. On a database that never had a profile it changes nothing: the answer is
`UNCHANGED` and the resource gets no `mariadb_plugins` block. There is no SQL registration.

Read `data.database.mariadb_plugins` on the database resource for `requested`, `verified`, `instances`,
`verified_instances` and `status`. `verified` is `null` while status is `PENDING`, even if some instances
already match, and equals the requested array when the status is `VERIFIED`. The status is `FAILED` when the change was
refused or an instance cannot start. While the profile is not verified, plugins can only be taken out: send a smaller
array, or `[]`. That does not wait for the instances. A matching physical restore
inherits the source profile; a target without support for the profile is refused before provisioning.

From v0.18.0 the portal writes the provider's `config.database.mariadbStagingGi` (GiB, for the copies of one MariaDB backup or
restore on a machine's disk) into a MariaDB database at create, with `SET_BACKUP`, `CREATE_BACKUP` and `bump-chart`. The runs of a
managed-services platform keep the key at half of the disk of its machines. To change it by hand, send the whole `config.database` back
with this one key changed ([the command](managed-dbaas.md#one-key-of-the-database-block)): `PUT /api/v1/admin/service/{id}`
replaces that block, and a body with this key alone deletes the engines, the backup store and the rest. `0` or `null` takes the
figure away. Of all keys of the block only this one, `mariadbStagingGiByRun` and the `closed` of an engine that is in the body stay
when the body leaves them out, and on a managed-services platform's provider the entry that a run wrote for an engine of
`status.databaseEngines` when `engines` leaves it out. Any other engine that `engines` leaves out is not offered any more, whatever its
`closed` said. A save that would sell MariaDB there on a database chart before 0.7.0, where the platform had set 0.7.0 or later, is a
`409` that names both: a page opened before an upgrade sends the chart from then. When the
provider has no such key, or no longer, the same requests take the figure out of the database, and the chart's default of 20
holds. From chart 0.7.0 on a changed figure makes a new backup object, which takes one full backup
([managed-dbaas.md](managed-dbaas.md#a-mariadb-database-from-chart-070)).

If a run changes the backup settings while `PUT /api/v1/admin/service/{id}` saves a database provider, an unrelated
edit keeps the run's settings. A conflicting backup edit returns `409`. Read the provider again before saving.

For `DATABASE_CLUSTER`, send only the customer's `data.allowedCidrs` on create, restore or `SET_ALLOWED_CIDRS`.
An empty list allows all sources; an entry that is empty or not a CIDR is `400`. `data.database.allowed_cidrs` returns only customer entries (omitted when empty).
A restore does not copy the list of its source.

The read-only endpoint of a database (`SET_READ_ENDPOINT {"enabled": true}`) has three fields in `data.database`:

- `read_endpoint`: `true` when it is on. Always `false` for one instance and for an engine that has none.
- `read_endpoint_host`: the address to read from, empty until there is one. The port is the database's `port` for postgresql and
  `3307` for mysql and mariadb, which use the address of the writer.
- `read_endpoint_lb`: `true` when the endpoint has a load balancer of its own (postgresql), which the price plan can bill.

`data.database.platform_access` shows the configured maintenance addresses, not a live connection check. For example:
`{"cidrs":["192.0.2.20/32"],"reason":"Configured for updates and checks. Changes may take time to apply."}`.
The project's service list includes `platform_access` for the create form. Writes naming platform fields or `clientAllowedCidrs` return `400`.
The operator sets [Platform addresses](configuration.md#cloud-providers) on the location, not on each database.

From v0.18.0 `{"action": "UPDATE_SYSTEM_IMAGE"}` moves a PostgreSQL database made on Debian 11 to the image on Debian 13, same
major version, in place. Start with empty `data`. A successful request answers `{"result": "UPDATING"}`. It first looks into every logical database,
which can take 30 seconds. The row has `database.system_image_update: true` while the action is for this database, and
`database.system_image_updating: true` until no instance runs the old image and the primary runs the new one. Another engine answers `400`.

If only ordinary indexes need rebuilding, the first call returns `409` with `errors.details.reason: "indexes_need_rebuild"`.
`errors.details.indexes` lists `database` (logical database), `name` and `table` (schema-qualified), `size` (bytes) and `reason`.
`noRows: true` means there were no matching rows on which to test the index expressions.
With any blocker, the reason is `system_image_blocked`: the message names the blockers, and `indexes` lists the indexes
that could be rebuilt separately. No confirmation can override a blocker. An index whose predicate or expression fails when
ProxCloud tries it is a blocker, with the reason.

After approval, send **all and only** the returned `database` and `name` pairs, without changing quoting. For example:

```json
{"action":"UPDATE_SYSTEM_IMAGE","data":{"rebuildIndexes":[{"database":"app","name":"public.threads_search"}]}}
```

Malformed lists return `400`. A changed set, even an empty one, returns `409` with the new list. On acceptance a durable
job saves the definitions, drops the indexes, checks again and requests the new image. It builds nothing until every instance
runs the requested image, even if the rollout takes hours. If the operator reverses the change, it waits for the old image instead.
The job holds `UPGRADE`, another image update and a restore from this database (`409`) for at most 30 minutes after requesting
the image. While it waits longer than that, a restore needs a `targetTime` that has passed. The usual readiness checks still apply. A missing index holds none of these actions. Deleting the database ends the job.

The row then has these fields, each only while it applies:

- `database.index_rebuild: true` while the job creates indexes, or waits for an image that is late.
- `database.system_image_error`: why the update stopped or, after 30 minutes, which indexes are waiting for the rollout.
- `database.can_leave_index_out`: whether all instances run the requested image when there are missing indexes.
- `database.missing_indexes`: the indexes that are not there (`database`, `name`, `reason`, `ended`). With `ended: false` the job
  tries again with increasing delays. With `ended: true` it cannot: the table, the column or the logical database is gone, or
  something else has the name.

Three actions go with them, under the same project management permission. `RETRY_INDEX_REBUILD` and `LEAVE_INDEX_OUT` answer
`409` `No index is missing` when `missing_indexes` is empty; `GET_INDEX_DEFINITIONS` only when, besides, no dropped index
waits to be created. Each also answers `409` `The database has changed` when the database was replaced or is being deleted.

- `GET_INDEX_DEFINITIONS` with empty `data` returns `database`, `name` and `definition` of each missing index in `result`, also
  of those that were dropped and still wait for the image or for their turn. A definition is forgotten once its index is back
  or left out, and with the database.
- `RETRY_INDEX_REBUILD` with empty `data` has the job try now.
- `LEAVE_INDEX_OUT` with `database` and `name` in `data` gives an index up. The row no longer names it, and its definition is
  no longer returned. The action checks the instances again and returns `409` if any is not running the requested image.

Every `409` has changed nothing
([what is checked, and what to do](managed-postgresql-version-baseline.md#update-in-place-the-owner)):

| HTTP | Text begins with |
|---|---|
| 409 | `Nothing was changed. The new image sorts text by other rules`: the objects and settings that depend on that, or cannot be judged, are named |
| 409 | `ProxCloud could not reach this database`: ask the operator to check Platform addresses and routing, not the customer to change Allowed CIDRs |
| 409 | `ProxCloud could not look into this database`: the operator can check the API log |
| 409 | `This database already has the newer system image, or is moving to it` |
| 409 | `The disk of this database is full`: grow the storage first |
| 409 | `The backup … is not complete`, `The system image is updated only while the database is ready`, `An earlier change of this database is not applied yet`, `This database was changed while ProxCloud looked into it` |
| 409 | `PostgreSQL 14 is out of support`, `Your platform operator has no newer system image`, `This database is on a database chart that has no newer system image` |

From v0.18.0 a MariaDB database answers `400` to `SCALE_REPLICAS`, `UPGRADE`, `MANAGE_ACCESS` with `backupFirst: true`, and on the
platform's store to a schedule that can run more than once a day and a retention over 7 days
([managed-dbaas.md](managed-dbaas.md#what-a-mariadb-database-does-not-take)). `CREATE_BACKUP` answers `503` while that store
does not answer or has no bucket for the project. A refused backup request has `errors.details.reason` = `mariadb_backup`. In the service list an entry of `databaseEngines`
with `closed: true` takes no new empty database (`400`), and `retiredVersions` lists every version that a new database cannot have
and an existing one is still backed up and restored on. The entry of `mariadb` has `backupDataGiB` where the location has a backup
store: about how much data one database can have for its backups to work
([managed-dbaas.md](managed-dbaas.md#provider-registration)).

From v0.18.0 `RESET_PASSWORD` and `RESET_USER_PASSWORD` of a MariaDB database answer only when the server takes the new
password. That is after some seconds as a rule; the portal waits for it up to 35 seconds and answers within 55, whatever happens.
`503` hands out no password, and its message says which of three it is: nothing was changed; the old password is back, was checked and works; or
the old one is being put back and could not be checked yet. After the last one the server may refuse the old password for as long as
the database operator is away or an instance is not ready: try it, and reset again if it is refused
([managed-dbaas.md](managed-dbaas.md#a-new-password-of-a-mariadb-database)).

From v0.18.0 `{"action": "REBUILD_INSTANCE", "data": {"instance": "pc-d-1a2b3c4d-1"}}` deletes one instance of a
postgresql or ferretdb database that cannot follow its primary, with its volume, and the operator makes a new one from the
primary. It answers `{"result": "REBUILDING"}`. The database's row names such instances:
`database.stuck_instances: [{"name", "since", "reason", "rebuild"}]`, absent when there is none; the action is for the ones
with `rebuild: true`
([managed-dbaas.md](managed-dbaas.md#an-instance-that-does-not-follow-its-primary)).

The lists of `MANAGE_ACCESS` are the whole new state: a database that is not in them is dropped with its data, also one that
another request added after you read them. From v0.18.0 `data.expected` guards against that: `{"databases": [{"name"}], "users":
[{"name", "databases", "roles"}]}`, as `database.databases` and `database.users` of the row had them. They are compared with what is in place when the change is
written, in any order and without the owners. Without `expected` nothing is compared, as before. The customer's console always sends it.

From v0.20.0 a user that `MANAGE_ACCESS` leaves out of a PostgreSQL database can no longer sign in, usually after some seconds and
within about a minute while the database runs. Before, such a user kept its login. The answer does not wait for it: until the removal is complete the row has
`database.removing_users: [{"name", "message"}]`, with `message` only when the server refuses the change. The field is absent when no user is
being removed. The objects that the user owns stay. Two actions, for PostgreSQL alone (`400` on another engine), are about roles that can
sign in and are not in the list: users removed before v0.20.0, users that a restore brought back, and roles made with SQL.

- `LIST_UNMANAGED_USERS` with empty `data` answers `{"result": {"users": ["old_user"]}}`.
- `REMOVE_UNMANAGED_USER` with `{"username": "old_user"}` takes the login and the password of the role away and ends its
  connections. It answers `{"result": "REMOVED"}`, and `404` for a name that is not on that list.

Both answer `503` with `errors.details.reason` = `users_unreachable` when the portal cannot reach the database, and `409` when the
portal's login may not change the role
([managed-dbaas.md](managed-dbaas.md#a-removed-postgresql-user)).

From v0.18.0 `CREATE_BACKUP` of a database answers `{"result": "BACKING_UP", "requestedAt": "2026-12-24T12:00:00Z"}`. The run you asked for has a
`createdAt` in `LIST_BACKUPS` that is not before it. An earlier run may still be on its way and end after your request.

From v0.18.0 the backups of a MariaDB database are read from the store. `LIST_BACKUPS` answers one entry for each file, with
`sizeBytes`, and before them the last run while that left none (`phase` `running`, `pending` or `failed`, with `error`). It
answers `503` when the store does not. The database's row has `database.last_backup` (`{phase, started_at, completed_at,
error}`) and, on a restored one, `database.restored_from` (`{id, backup_at}`, without `backup_at` on one made before). A create with `restoreFrom` takes the
`name` of a file as `backupName`, or a `targetTime`, not both, and refuses one that is not text (`400`). It answers `409` when there is no such backup and
`503` when the store does not answer, and then nothing was created
([managed-dbaas.md](managed-dbaas.md#the-backups-of-a-mariadb-database)).

On a provider explicitly configured for [database lifecycle registration](managed-dbaas.md#database-lifecycle-registration),
`POST /project/{id}/cloud` reserves a database row before creating its marker and Application. A `202` with
`data.database.status` = `CREATE_UNCONFIRMED` on that row is **not** a confirmed create. Keep the row ID,
do not repeat the create with another key, and ask the operator to reconcile it. A subsequent list cannot
adopt an Application merely because it has the expected name.

On an [opted-in Kubernetes provider](managed-k8s.md#optional-cluster-lifecycle-registration), a cluster create
with uncertain provider results returns `202` with the original row ID and `data.cluster.status = CREATE_UNCONFIRMED`.
Keep the key and row; do not submit a replacement create. Ask the operator to reconcile the original operation.
For a confirmed registered cluster, `DELETE` starts a durable operation. `data.cluster.status` stays `DELETING`
through cleanup; `data.deleteAcceptedAt` is the control-plane billing cutoff. `data.releaseVerifiedAt` records
the release checks, not final marker removal. Poll the same row. A lost response or a failed enqueue does not
cancel an intent. An unregistered cluster can still disappear from the cache before its release completes.

For a registered database, `DELETE` retains the row at `data.database.status = DELETING` and returns `202`
on success. A failed or lost response can also leave a committed intent; read the same row before retrying.
`data.deleteAcceptedAt`, when present, is the original zero-grace Kubernetes acceptance time, not the end of cleanup.
`data.releaseVerifiedAt` records the Kubernetes cleanup check. The row remains `DELETING` until a subsequent
sweep confirms marker absence and archives it. Both timestamps are UTC RFC3339 and read-only.
For an unregistered database the row can still disappear before cleanup ends.
When the Application is present the portal checks its project, service and marker, then conditions the delete on
the observed Application UID. A missing or changed marker prevents that delete. The cleanup sweep records a
separate internal check of Kubernetes LoadBalancer Services before removing a bound marker. Neither `202` nor
a later `404` proves release of an address, a disk or a backup.

Once every replica is at API level 9 or higher, check durable registration and teardown with
`GET /api/v1/project/{id}/cloud/{resourceId}?lifecycle=true&serviceId={serviceId}&type={type}` and
`type=DATABASE_CLUSTER` or `type=KUBERNETES_CLUSTER`. You can send `X-Service-Id` instead of `serviceId`;
if you send both, they must agree. This read takes the normal project resource read permission, does not
refresh the provider, and returns only `data: {projectId, id, serviceId, type, state}` and, for confirmed
live clusters, the recorded `computeServiceId` of the workers. This is not the provider's current placement default.

| `state` | Meaning |
| --- | --- |
| `LEGACY` | The live row has no lifecycle registration. |
| `CREATE_UNCONFIRMED` | Creation was reserved but identity was not confirmed. |
| `REGISTERED` | The live row has confirmed registration and no durable delete intent. |
| `DELETING` | A registered delete intent is durable. Cleanup can still be pending even if `data.releaseVerifiedAt` is set on the ordinary row. |
| `RELEASED` | The exact registered row was archived after its marker was verified absent. This does not certify physical storage erasure or backup removal. |

The scoped read returns `404` for a mismatched scope, a missing row or an archive without final release evidence.
Ordinary detail reads are unchanged and still return `404` for all archived rows.

From v0.18.0 the row of a MariaDB database has `database.storage_restarts: true` when a larger disk restarts its instances: with
several instances and backups, from chart 0.7.0 on. It goes by what the database runs with, also while `database.backup.policy`
is `unavailable`.

A MariaDB database is restored with the `root` password of its source. A create with `restoreFrom` of a database that is not in the project any more
answers `400`; for a MariaDB database it works until the periodic sweep has removed that password, some minutes after the delete, and answers `409` from then on.
The backups of a deleted database stay in the platform's own store for as many days as it kept them, and about two more, and cannot be restored
([managed-dbaas.md](managed-dbaas.md#when-backup-files-leave-the-store)). Before v0.18.0 they stayed for good.
A backup that was taken while the database had one instance, or of which that is not known, goes into one instance only: its entry in
`LIST_BACKUPS` has `restoreMaxReplicas: 1`, and a create with `restoreFrom` and more `replicas` answers `400` with the reason.
`database.restore_max_replicas` says the same of the newest backup, which a restore without a choice takes. Both are absent where there is no limit.
An entry with `restorable: false` is a file that no create at this location takes, whatever the number of instances
([managed-dbaas.md](managed-dbaas.md#what-a-mariadb-restore-needs-of-its-source)).

From v0.18.0 the row of a postgresql or ferretdb database whose disk is full has `database.disk_full: true`, absent
otherwise, and `database.status_message` says what to do. `RESIZE_STORAGE {"storageGiB"}` then enlarges the volumes of all
its instances, and also takes the size the database has already, when an earlier growth did not reach them; at any other time that is a `400`
([managed-dbaas.md](managed-dbaas.md#when-the-disk-is-full)). One `409` of it does change something, and says so: "The new size of
40 GiB is stored, and not every volume of this database was enlarged to it yet. If the disk is still full in a few
minutes, send 40 GiB again".

From v0.18.0 the row of a postgresql, ferretdb or mariadb database has `database.disk`, read every five minutes: `{state, message, used_percent,
instances: [{name, used_percent}], read_at, grown_at}`. `state` is `ok`, `almost_full` (an instance is at 85 % or more), `full` (writes that need
room fail, also while the database is `READY`; `message`, or `disk_full`, says from what that is known) or `unknown`. `message` is the sentence the consoles show, absent when there is
nothing to do, and with `disk_full`, whose `status_message` says it. `used_percent` is the fullest instance, absent while the state is `unknown` or nothing measures the disk. `instances` lists
the ones that were measured. `grown_at` is there for 25 minutes after the storage grew; in the first 10 the state is `ok` or `unknown` only. A reading that is older than
20 minutes, or of another storage size or number of instances than the row has now, is answered as `unknown`. A row that was not read yet has no `disk`: take that as `unknown`
([managed-dbaas.md](managed-dbaas.md#how-full-the-disk-is)).

From v0.15.0 the changes of one cluster (`UPGRADE`, `SET_NODE_GROUPS`, `SET_HA` (v0.17.0), `SET_FIXED_NODES_ANNOUNCE` (v0.18.0), `SET_OIDC`, `SET_ALLOWED_CIDRS` (v0.20.0), `SET_ADDONS`, `APPLY_PLATFORM_UPDATE`
and the operator's) run one at a time: a change waits up to 30 s for another change of the same cluster, then answers
`409 Another change of this cluster is running. Try again in a moment.` and changes nothing (the load balancer
controller enable, the CSI gateway switch and the block volumes action below take the lock before their first write).

From v0.17.0 each of them is a `404` for a cluster that is gone or being deleted, also when the delete lands while the
change runs; before, such a change could make the deleted cluster again. Turning on block
volumes is an error, not a success, when the management cluster took it and does not answer the read after it: look at
the cluster, or send it again.
From v0.18.0 one cluster of a provider at a time moves to another cluster chart whose control planes request CPU (0.2.2 or later). While
another one is doing so, `APPLY_PLATFORM_UPDATE`, the operator's bump of one cluster, the load balancer
controller enable and the CSI gateway switch answer
`409 Another cluster at this location is replacing its API servers for the same update. That goes one cluster at a time, so that the APIs of the others keep answering. Nothing was changed. Try again in a few minutes.`
It ends when Kamaji has gone through the other control plane's new settings and reports it `Ready`, or after 15 minutes. A change
that keeps the cluster's chart waits for nobody, nor does the clean-up after a CSI gateway switch. The operator's bump of all
clusters (`POST /api/v1/admin/service/{id}/k8s-clusters/bump-chart`) answers `{"chartVersion", "bumped", "waiting", "errors"}`: `waiting` counts
the clusters whose turn has not come. Send it again, every 15 seconds for example, until it is 0. `errors` has a text for each cluster that was not moved. A cluster with one
API server that could not be moved to such a chart holds back those with several: they are in `errors` too, and nothing was changed on them. Send the version with it,
`{"chartVersion": "0.3.2"}`: when the provider's is another one by then the answer is a `409` and no cluster is moved. Without a
body it moves them to whatever the provider pins at that moment
([managed-k8s.md](managed-k8s.md#cpu-of-a-hosted-control-plane)).
`APPLY_PLATFORM_UPDATE` and the operator's bump answer a `409` that names the chart version needed when the provider's
chart lacks a controller the cluster runs: block volumes through the gateway (0.1.7), NGINX Gateway Fabric (0.1.10), the
load balancer controller (0.1.17). From v0.18.0 so does a cluster with block volumes on chart 0.3.2 or later when the provider's chart is an older one, whose
[storage driver can format a disk](managed-k8s.md#a-storage-driver-that-can-format-a-disk). The load balancer controller enable and the CSI gateway switch
answer the same, before they replace a credential.
From v0.20.0 a cluster's row carries `registry_identity_update: true` when the cluster is on the provider's chart (0.3.5 or later) with
Kubernetes 1.35 or later, and the site's enabled container registries are not the ones its workers are set up for. `APPLY_PLATFORM_UPDATE`
with `{"registryIdentity": true}` in `data` then writes them, which replaces every worker once. Without it an update that keeps the chart leaves
the workers alone. Any other type than a boolean is a `400`. An update that moves the chart always writes them.

`/api/v1/admin/service/{id}/k8s-clusters/{clusterId}/worker-firewall` is the Proxmox VM firewall of one cluster's
workers ([managed-k8s.md](managed-k8s.md#worker-firewall); Protect verified on one worker only). `GET` (`admin:service:read`) reports
and writes nothing; `POST` protects the workers and answers after it has watched the nodes, up to a minute, or `409`
with the reason when it refused or took the firewall off again; `DELETE` removes the firewall and the cluster's
security group, or answers `409` and changes nothing when a worker is on a node that is down or another server uses
the group (both need the provider manage permission). A `POST` cut short by a proxy timeout goes on to its end: read
the state with `GET`. `POST` reports Nodes that match neither a running cluster VM with a reserved worker address nor
the bound physical worker in `unmatchedNodes`. They do not enter the Lease watch or stop protection. `verified` is
true only after a change when at least one matched Ready worker was watched and all watched Leases renewed. A failed
watch rolls back first-time protection only.

```json
{"clusterId": "pc-c-0a1b2c3d", "protected": true, "group": "g1a2b3c4", "groupName": "k8s-pc-c-0a1b2c3d", "enforced": true,
 "verified": true, "workers": [{"vmid": 141, "name": "pc-c-0a1b2c3d-workers-pve1-abcde-1", "node": "pve1", "status": "running", "secured": true}]}
```

`GET /api/v1/admin/service/{id}/block-volumes` (`admin:service:read`, from v0.17.0; not verified on a lab) says whether
tenant clusters get block volumes and why not, for a Proxmox provider or for a Kubernetes provider (`400` for another
kind). A Kubernetes provider answers for the Proxmox provider in its `config.cluster.proxmoxServiceId` and every
enabled one that lists its `config.cluster.pveApiUrl`, or without the key for every enabled one, and is `available` when one of them is. It asks Proxmox for the gateway token's rights, at most 10 s per
provider. It does not look at which PVE nodes the stores are on: `kubernetesBlockVolumes` on the project's list does.

```json
{"available": true, "code": "", "message": "Block volumes are on: one StorageClass per storage profile that holds boot disks (std). Default: std.",
 "url": "https://192.0.2.7:8444",
 "providers": [{"id": "6a5f…", "name": "lab", "tokenId": "csi@pve!gateway-0a1b2c3d", "available": true, "code": "", "message": "…"}]}
```

`code` is `""`, `gateway_off`, `gateway_certificate`, `no_token`, `token_refused`, `rights_missing`, `unknown`,
`chart_too_old`, `class_names`, `shared_workers` or `not_called`; the last two are available. What each means:
[managed-k8s.md](managed-k8s.md#9-how-a-cluster-lands-on-proxmox), "Turning block volumes on".

`POST` on the same path (`admin:service:manage`, a Proxmox provider, else `400`), body none or `{"rotate": true}`, makes the
gateway's Proxmox token work: a new one when there is none, when Proxmox does not accept it, or with `rotate`; otherwise
only the rows it lacks are written. It answers the shape above plus `leftToken`: `""`, or the id of a replaced token
the portal did not make, or whose user's tokens it may not list, and left on Proxmox. The new secret is in no answer. `409` with the text of `gateway_off` or
`gateway_certificate`, or `Proxmox refused the gateway token: <reason>. Run the managed-services script again as root on
a node, then try again.` A datacenter `token-policy` that prevents non-expiring API tokens also returns `409` and names
that policy without returning the raw Proxmox error. `502` when Proxmox or the database does not answer; when the save's
outcome is not known, the text names the new token and both stay on Proxmox.

`POST /api/v1/admin/service/{id}/k8s-clusters/{clusterId}/csi-gateway` (`admin:service:manage`) migrates a cluster
with a tenant-side CSI controller. Start with `?dryRun=true`. Independently verify ownership of each unregistered
disk, attached or not. Pass the exact `pv` and `volid` from `refused` as `?adoptDetached=<pv>=<volid>,<pv>=<volid>`.
A PV name alone or repeated PV returns `400`. Approval cannot override conflicting claims, foreign attachments or
unread inventories. A refusal stops the migration with `409`; `?force=true` continues **without** adopting refused
disks, so pods cannot attach them. See [Moving a cluster onto the CSI gateway](managed-k8s.md#9-how-a-cluster-lands-on-proxmox).

`POST /api/v1/admin/service/{id}/k8s-clusters/{clusterId}/block-volumes` (`admin:service:manage`, from v0.17.0; not verified
on a lab) gives one existing cluster without block volumes its StorageClasses, one per storage profile
whose id can be the name of one. `?dryRun=true` only reports;
`?makeDefault=true` accepts that the cluster's default class changes; `?skipClusterCheck=true` goes on when the cluster's
API does not answer the portal.

```json
{"clusterId": "pc-c-0a1b2c3d", "dryRun": false, "chartVersion": "0.1.21",
 "storageClasses": ["std"], "defaultClass": "std", "previousDefault": "shared-file", "clusterChecked": true}
```

It is a `409` with the reason, in a dry run too, when the cluster has block volumes, runs the older tenant-side
controller (`…/csi-gateway`), has a StorageClass or CSI driver of the same name, has another default class and
`makeDefault` is not sent, runs a cluster chart before 0.1.7 (apply the platform update first), or cannot be read; when
its project is being deleted or its workers are not in the project's pool; and with the text of any `code` above that is
not available. The customer has it as the cluster action `ENABLE_BLOCK_VOLUMES` with `{"makeDefault": bool}` as `data`
on `POST /api/v1/project/{pid}/cloud/{id}/action`: `{"result": {"storageClasses": ["std"], "defaultClass": "std"}}`, or
a `409` that names what the customer can change and otherwise sends them to the operator, or a `404` when the cluster is
gone or being deleted. The cluster list (`GET /api/v1/admin/service/{id}/k8s-clusters`) says per cluster `blockVolumes`
(`gateway`, `tenant` for the older controller, `shared` for the operator's own controller where the provider runs shared
workers, or `""`), `storageClasses` and `rwx`, and from v0.18.0 `diskFormatRisk: true` for a cluster with block volumes on a
cluster chart before 0.3.2, whose storage driver can format a disk that holds data; absent otherwise. It goes by the chart the cluster is pinned to, not by the driver that runs
([managed-k8s.md](managed-k8s.md#a-storage-driver-that-can-format-a-disk)). From v0.18.0 the answer also has `spreadClusters`, `{"<clusterId>": ["pve1",
"pve3"]}`: the clusters whose workers are on several Proxmox nodes that a `simple` zone does not connect
([managed-k8s.md](managed-k8s.md#one-proxmox-node-in-a-simple-zone)), and `spreadError`, a text, when not every worker could
be looked up and a cluster may be missing.

`POST /api/v1/admin/service/{id}/k8s-clusters/{clusterId}/load-balancer` (`admin:service:manage`) is "Enable load
balancer controller" for one existing cluster ([managed-k8s.md](managed-k8s.md); not verified on a lab): class-only
mode (Services of class `proxcloud.io/lb`), the chart pinned to the provider's version (0.1.17 or later), a credential
minted and its Secret written. Again on the same cluster it rotates the credential and sets the portal's controller
image, keeping the mode. A gate that does not hold answers `409` and names it (no gateway URL or controller image,
`sharedWorkers`, a chart too old, no `config.cluster.loadBalancer`, a public network the project may not use, workers
outside the project's pool, a network that is not the project's); a cluster that is not found or is being deleted
answers `404`.

```json
{"clusterId": "pc-c-0a1b2c3d", "chartVersion": "0.1.17", "image": "ghcr.io/mutex-solutions/proxcloud-api:v0.11.0"}
```

`GET` on the same path (`admin:service:read`) reads the cluster's load balancer: when its controller's credential
was minted and last used, the protocol of the gateway its controller named at that call (`controllerProtocol`, absent
before its first call) next to the portal's own (`protocol`), and the cluster's balancer row (`balancerId`, and in
`balancer` its status, appliances, each Service's address and state, and the listeners with their protocol; absent
before the first Service). A `controllerProtocol` below `protocol` is the controller of an earlier release: it gets
no UDP port served and none of its annotations but `proxcloud.io/lb-proxy-protocol` read, until the cluster is moved
to the provider's chart. `balancer.cluster.projectCerts` maps each project certificate id on the desired listeners to its Services as
`namespace/name`. Each `balancer.appliances[].tlsBindings` maps `ServiceUID:port` to the TLS file names that appliance
last confirmed. Only project certificates include `ids` and `service`. Secret bindings contain only `files`.
`pendingProjectCerts` lists additional Services by certificate id when a reload has no reply.
Neither confirmed nor pending certificates can be deleted while an appliance may still serve them. `certificates` lists certificates from Secrets only:
`id` is what a listener's `certificates` names, `secret` the Secret as `namespace/name`, then `subject`,
`dnsNames`, `notBefore`, `notAfter` and the public `fingerprint`; never a key. `data` is `null` when the cluster has no
controller, or when it is a cluster of another Kubernetes provider. The tenant has the same as the cluster action
`GET_LOAD_BALANCER` on `POST /api/v1/project/{pid}/cloud/{id}/action` (`{"result": ...}`, `null` without a
controller). `balancer.cluster.kept` lists the addresses the cluster keeps: the ones Services left behind with
`proxcloud.io/lb-keep-address: "true"`, billed and in the floating IP quota, on no Service. The tenant gives one back
with the cluster action `RELEASE_LOAD_BALANCER_ADDRESS` and `{"address": "203.0.113.30"}` as `data` on the same
route: `{"result": "RELEASING"}`, and the address returns to the pool once no appliance holds it; `404` for an
address the cluster does not keep (one a Service is on, another cluster's, any other) and `409` while the balancer
is being changed. There is no operator route for it. The cluster's mode is in the list: `loadBalancer` (`default`, `class-only`, absent without a controller)
per cluster of `GET /api/v1/admin/service/{id}/k8s-clusters`, and `load_balancer` in the tenant's cluster row.

```json
{"controllerSince": "2026-11-20T08:00:00Z", "controllerLastSeen": "2026-11-21T09:41:00Z", "controllerProtocol": 2, "protocol": 2,
 "balancerId": "6a5f…",
 "certificates": [{"id": "3c1e…", "secret": "shop/shop-tls", "subject": "CN=shop.example.com", "dnsNames": ["shop.example.com"],
  "notBefore": "2026-09-01T00:00:00Z", "notAfter": "2027-03-02T00:00:00Z", "fingerprint": "9f2a…"}],
 "balancer": {"status": "ACTIVE", "ha": true, "appliances": [{"serverId": "311", "node": "pve2", "holdsVip": true, "state": "up"}],
  "cluster": {"id": "pc-c-0a1b2c3d", "services": [{"uid": "…", "namespace": "shop", "name": "web", "vip": "203.0.113.21", "state": "ready"}]}}}
```

`GET /api/v1/admin/service/{id}/k8s-clusters/{clusterId}/machines` (`admin:service:read`) is the operator's detail,
read live from the management cluster:

```json
{"proxmoxCluster": {"conditions": [{"type": "ProxmoxAvailable", "status": "True"}]},
 "machines": [{"name": "pc-c-1-workers-pve2-x7k2p-9d4tq", "nodeGroup": "workers", "phase": "Provisioned",
   "lastUpdated": "2026-11-17T09:20:00Z", "nodeRef": "", "vmid": 142, "proxmoxNode": "pve2",
   "addresses": ["10.20.0.12"], "code": "not_joined", "attention": true, "ready": false, "failureMessage": "",
   "conditions": [{"type": "NodeHealthy", "status": "Unknown", "reason": "NodeDoesNotExist",
     "message": "Waiting for a Node with spec.providerID proxmox://142 to exist", "lastTransitionTime": "2026-11-17T09:20:00Z"}],
   "joinError": {"errors": ["('scripts_user', RuntimeError('Runparts: 1 failures (runcmd) in 1 attempted'))"],
     "logTail": "+ kubeadm join 192.168.140.101:6443 --token [MASKED] ...\ndial tcp 192.168.140.101:6443: i/o timeout"}}],
 "healthChecks": [{"nodeGroup": "workers", "nodeStartupTimeoutSeconds": 1800, "maxUnhealthy": 1,
   "expectedMachines": 2, "currentHealthy": 1, "remediationsAllowed": 0}]}
```

`conditions` joins the Machine's and its ProxmoxMachine's. Messages have credentials cut out and are clipped to 400
characters. `404` for a cluster that is not this provider's; `502` with "re-apply deploy/mgmt-cluster/rbac.yaml" when
the service account may not read Machines.

`joinError` is present only for a machine with `code` `not_joined` and `attention` true, on at most five machines
of one answer: what cloud-init in the worker says, read at this request through the Proxmox guest agent
(`errors` of `/run/cloud-init/result.json`; `logTail` an excerpt of `/var/log/cloud-init-output.log`: from the last
`kubeadm join` to the end, without the SSH host key output, at most 6000 bytes, with `[... N lines left out ...]`
where a long join was shortened) and never stored. kubeadm bootstrap tokens, CA hashes, certificate keys and other credentials are replaced by
`[MASKED]` or `[REDACTED]`. The read permission is enough for it: a caller with `admin:service:read` makes the portal
read these two files in the worker. `readError` instead says in general words why nothing could be read. `healthChecks` are
the node groups' MachineHealthChecks (cluster chart 0.1.14 and later), `[]` when there is none or the service
account may not read them. No tenant route carries either field.

`POST /api/v1/admin/service/{id}/k8s-clusters/{clusterId}/machines/{machine}/replace` (`admin:service:manage`),
body none or `{"confirm": true}`: deletes that worker Machine, so that Cluster API makes a new one on the same
Proxmox node; the node group's count, placement and the project's quota are not touched. `200`
`{"result": "REPLACING"}`. `409` with `details.reason` `last_ready_node` when the machine is the only Ready node of
its node group and `confirm` is not true; `409` when it is already being removed; `404` for a machine that is not a
worker of this cluster; `502` when the service account may not delete Machines, with what to apply
(`deploy/mgmt-cluster/rbac.yaml`, or platform chart 0.1.3). A tenant has the same as the
cluster action `REPLACE_MACHINE` with `{"machine": "<name>", "confirm": false}` on
`POST /api/v1/project/{pid}/cloud/{id}/action`, with the same answers (`{"result": "REPLACING"}`; the `502` there says to contact the operator). The
machine's name is the name of its Cluster API Machine. Its server is made with the same name, so it is normally the
server's name in the project. `RENAME` changes the server's only, and the new name then answers `404`: the Kubernetes
node keeps the machine's name (`kubectl get nodes`), `node_groups[].progress.machineNames` has the names of the
machines that need attention, and the operator's Machines view has them all.
[managed-k8s.md](managed-k8s.md#a-worker-that-does-not-join) has the limits.

Uploading a catalog on an air-gapped site: `POST /api/v1/admin/template-updates/catalog/upload`
(`admin:service:manage`, audited `template_catalog.uploaded` with the actor and the before/after marks)
with `{"catalog": "<base64 catalog.json>", "manifest": "<base64 manifest.json>", "bundle": "<base64 bundle.json>"}`
— the artifact's three exact files, `manifest.json` being what `oras manifest fetch …@<digest>` prints —
each field bounded after decoding (256 KiB, 64 KiB, 64 KiB; the JSON body is bounded to the three
fields as base64 plus 32 KiB for the rest, and the serial reset with the same fields shares that bound). The three files are bound together before
verification exactly as the registry fetch path binds its responses (the manifest's sha256 is the
accepted digest, its `catalog.json` layer must name the uploaded document, the bundle's statement
subject must be that manifest digest) and the bytes are verified offline with the embedded Sigstore
trusted root — no TUF refresh, no registry request — with the same identity policy, serial rules and
acceptance path as a fetched catalog, in one transaction under the catalog lock. `200`
`{"serial": "20261212100000", "digest": "sha256:…"}`. `GET /api/v1/admin/template-updates/catalog`
then reports the source as `uploaded` (with `lastUpload`, naming the actor of the acceptance
that produced the stored last-good) while that upload is its origin — an accepted registry read
clears it — and `registry` when a mirror host is configured; an uploaded serial reset re-marks
the proof on its own actor and a fetched one clears it. A refusal carries the same fixed codes as a fetched candidate in `errors.details.code`
(`catalog_wrong_identity`, `catalog_downgrade`, `catalog_below_floor`, `catalog_serial_future`,
`catalog_serial_stale`, `catalog_revoked_locally`, `catalog_equivocation`, `catalog_invalid_document`), `400` for a malformed
or unbounded body/upload field (`catalog_invalid_upload`, `catalog_invalid_size`,
`catalog_invalid_manifest`), `409` for any policy or verification refusal of the candidate (the
serial reset's own `catalog_state_changed` and `catalog_invalid_recovery_target` layer on top at
`409`; its request checks before anything is fetched answer `400`), `503` `catalog_check_failed`
only when the site cannot answer (database, registry or verifier unavailable) — one mapping both
routes share — and `409` `catalog_disabled` when the catalog mode is `off`. A refused upload is audited as one FAILURE `template_catalog.uploaded` operator event, and a
refused serial reset as one FAILURE `template_catalog.serial_reset` operator event
(`resourceMetadata.source` `uploaded` or `registry` by where the target came from): the real actor,
the fixed refusal code, the candidate's manifest digest once the manifest was read and its serial
once the document verified — never the uploaded bytes; a refusal of a malformed body records no
candidate. The request checks before any candidate is read (a malformed HTTP body, the
confirmation, a stale state, the pin) and a site whose database cannot be reached write no event. A refusal as
`catalog_downgrade` (an upload in `follow` mode; a serial reset accepts an older target) or `catalog_equivocation`
(an upload or a reset target with the stored serial and other contents) also carries `resourceMetadata.alert`, and `GET …/catalog` then reports
that code as `alert` with `refusedCandidate` `{code, serial, digest, actor, at}` until an upload or a serial reset is
accepted or the registry serves a newer catalog. The same `catalog`/`manifest`/`bundle` fields
on `POST …/catalog/serial/reset` supply an uploaded serial-reset target for a site that cannot reach
the registry. [template-updates.md](template-updates.md#air-gapped-upload-and-the-mirror-v0153).

Deleting a withdrawn template: `DELETE /api/v1/admin/template-updates/templates/{importId}` (`admin:service:manage`,
no body) destroys the template VM of that import with the disks its config names and frees the import receipt. It
answers `{"action":"delete","changed":[<vmid>],"complete":true}`, or `"unchanged": true` when the template was already
gone. A 409 carries `errors.details.code`: `not_withdrawn`, `template_published`, `template_mismatch`,
`template_present`, `job_running`, `smoke_running`, `linked_clones` (`details.vmids`), `runner_slots_unknown`, `busy` or `template_in_use`
(`details.users`: the clusters' node groups, provider versions and runner reservations that still name it); the message says the same in
plain words. `GET …/templates` offers it per row as `actions.delete` and gives the VM's name as `templateName`.
[template-updates.md](template-updates.md#delete-a-withdrawn-template).

Publishing a node image on every node: `GET /api/v1/admin/template-updates/publish-all?serviceId=…&digest=sha256:…`
(`admin:service:read`) reports one artifact's state on every node of a Proxmox provider, and
`POST /api/v1/admin/template-updates/publish-all` with `{"serviceId","package","digest","confirmDigest"}`
(`admin:service:manage`) advances it one step: it publishes what passed its smoke test and starts at most one import
or smoke test.

```json
{"digest": "sha256:…", "kubernetesVersion": "1.35.10",
 "nodes": [{"node": "pve1", "state": "published", "vmid": 9210},
           {"node": "pve2", "state": "smoke_queued", "vmid": 9211},
           {"node": "pve3", "state": "missing"},
           {"node": "pve4", "state": "skipped", "code": "node_down", "message": "The node is not online"}],
 "versionsLine": "\"1.35.10\": \"pve1=9210\"", "complete": false, "nodesMissing": [], "next": "wait",
 "actions": ["published pve1/9210", "smoke test queued pve2/9211"]}
```

`complete` is false while a node is down (`code` `node_down`): its copy cannot be read and is not in `versionsLine`.
`next` is `advance` (post again), `wait` (a job of the provider runs), `blocked` or `done`. `blocked` means a step
failed on a node: the node's `message` says what to do. An advance never repeats a smoke test or an import
(`smoke_failed`, `smoke_not_started`, `import_failed`), so posting again changes nothing until that is done. A
`publish_failed` is this post's own refused publish, and the next post tries that publish again.

Errors, each with a `code` in `details`: `409` `busy` (another advance of that provider runs), `digest_withdrawn`, `digest_withdrawn_upstream`,
`vm_updates_disabled`, `provider_missing`, `provider_disabled` or `provider_incomplete`; `400` `confirm_digest` (the
POST without a `serviceId` or a package or with a `confirmDigest` that is not the digest; the GET without `serviceId`
or `digest`, whose message names what is missing; a malformed digest); `502` `pve_unreadable` (the provider's nodes,
VMs or storage could not be read; nothing was changed); `503` `pve_unwired`. An advance that has to start an import
can also answer what the import does, without a `code`: `429` (GitHub rate limit), `502` (GitHub), `409` (no
verified catalog or working integration) or `400` (the artifact is refused).

When an advance has already published a node and then cannot start its next job, it answers `200` with the report,
`actions`, and `"error": {"code", "message"}` (`rate_limited`, a lifecycle code, or `next_step_failed`), so what it
did is shown and audited; `next` is then `advance`. The states and the rules:
[template-updates.md](template-updates.md#publish-on-all-nodes).

### Images with the NVIDIA driver — `/api/v1/admin/template-updates/nvidia`

From v0.19.0. The portal adds the NVIDIA driver to plain Ubuntu images that a Proxmox provider offers
([template-updates.md](template-updates.md#4a-images-with-the-nvidia-driver-from-v0190)).

`GET …/nvidia?serviceId=…` (`admin:service:read`):

```json
{"serviceId": "…", "vmUpdatesEnabled": true,
 "licence": {"by": "…", "at": "2026-12-26T10:00:00Z"},
 "geforce": {"on": false, "cards": ["pve1 0000:01:00.0 (gpu-pve1-0100)"], "silentNodes": []},
 "lines": [{"line": "ubuntu-2604", "os": "ubuntu-2604", "variant": "os", "nodes": ["pve1", "pve2"]},
           {"line": "ubuntu-2604-k8s-1.37.4", "os": "ubuntu-2604", "variant": "kubernetes", "kubernetesVersion": "1.37.4", "nodes": ["pve1"]}],
 "images": [{"id": "…", "line": "ubuntu-2604", "variant": "os", "node": "pve1", "state": "offered", "step": "succeeded", "vmid": 9310,
             "templateName": "ubuntu-2604-nvidia-202612261200", "version": "202612261200", "driver": "620.70.06", "packages": ["…"],
             "baseName": "pc-ubuntu-2604-202612200000", "baseVmid": 9200, "requestedBy": "…", "createdAt": "…", "updatedAt": "…", "users": []}]}
```

- `lines` are the plain images that can get the driver, with the nodes that have one. `licence` is absent until somebody confirmed it.
  `networkProblem` says why no image can be made (no smoke-test network).
- `images` are the jobs, newest first: every image that is there and the newest 50 others. `state` is `running` (`step`: `queued`, `building`,
  `installing`, `cleaning`, `testing`, `published`), `failed` (`code`, `message`), `offered`, `not_offered` (its catalog tag was taken off by
  hand or it was withdrawn before deletion) or `gone`. `users` names what still clones from it. For node images this includes desired and
  applied worker images. If the portal cannot read the clusters, `usageProblem` explains why usage is unknown. Do not treat an empty `users`
  list as permission to delete in that case. `warnings` lists what the job could not clean up and the commands to do it.
- `geforce.cards` are the GeForce cards of the provider's GPU mappings, and those without a name; `silentNodes` did not say what they have.

`POST …/nvidia` (`admin:service:manage`) with `{"serviceId", "lines": ["ubuntu-2604", …], "acceptLicence": true, "geforce": false}` queues one job per
line and node and answers `{"jobs": [{"id", "line", "node"}]}`. A job of the same line and node that has not ended is answered instead of a second
one; one that the portal had started by itself (`requestedBy` `system:plain-image`) is the caller's from then on. `acceptLicence` says that NVIDIA's licence applies to you, who run the site; it is needed once per provider. `geforce`
sets `config.nvidiaDriver.geforce`; without it the switch stays as it is. Errors carry `errors.details.code`: `409` `licence_not_accepted`,
`line_missing` (no such plain image is published), `smoke_network_unset`, `smoke_network_invalid`, `smoke_network_management_bridge`,
`vm_updates_disabled`, `provider_missing`, `provider_disabled` or `provider_incomplete`; `400` `no_lines` or `base_unusable` (a plain image without
a usable name in Proxmox); `502` `pve_unreadable` or `smoke_network_unverified` (a node's networks could not be read). A call that is
refused starts no job and keeps neither the yes nor the switch.

`DELETE …/nvidia/{id}` (`admin:service:manage`) destroys the image with the disks its config names: `{"action": "delete", "changed": [9310],
"complete": true}`, or `"unchanged": true` when it was gone already; `warnings` names a disk that Proxmox kept. `409` `not_made`, `job_running`,
`linked_clones` (`details.vmids`), `template_in_use` (`details.users`) or `busy` (an image is being published, deleted or
given to a node group; try again); `404` `not_found`; `502` `clusters_unreadable` (the clusters that may use a Kubernetes node
image cannot be read). `PUT /api/v1/admin/service/{id}` answers `409` for the same moment when it changes `config.templates`.

### Projects whose metering waits — `GET /api/v1/admin/service/{id}`

A Proxmox provider's answer has `meteringWaits` while the per-minute sampler cannot prove the VMs of one or more
projects. It is read at each request, and absent when no project waits:

```json
"meteringWaits": [{"projectId": "p1", "project": "Shop", "lastOkAt": "2026-12-22T10:40:00Z", "billingStopped": true,
  "reason": "VM 101 is locked (migrate)"}]
```

`lastOkAt` is the last sample that proved the project. `billingStopped` is true once that is more than 30 minutes ago:
its resources on this provider are not billed until it is proved again, and that time is not billed later
([billing.md](billing.md#metering-staleness)). `reason` names VMs and nodes, for the operator.

The same answer has `leftLocks` while VMs of the provider are locked by a Proxmox task that is gone. `projectId` and `project`
are absent for a VM in no project; a project that is disabled or being deleted is named like any other:

```json
"leftLocks": [{"vmid": 101, "name": "web", "node": "pve1", "lock": "backup", "projectId": "p1", "project": "Shop",
  "since": "2026-12-22T10:40:00Z"}]
```

An operator [takes the lock away](vm-inventory-safety.md#a-lock-that-nobody-holds). Until then every action on the server that
the lock stops answers `409`, says what was cut off and asks the customer to contact support.

### New resources

`PUT /api/v1/admin/service/{id}/offer` needs `admin:service:manage`. Change one product at a time:

```json
{"service":"database","offered":false}
```

Except for `server-import`, `server-media` and `load-balancer-http`, `false` adds the name to `config.notOffered`; `true` removes it. You can set the initial `config.notOffered` when you register a provider.
After that, only the offer route changes it. The API returns the updated provider (`200`) and records
changes in the audit log. An invalid body or a product of another provider returns `400`; a missing provider returns `404`.

| Provider | Service names | Exceptions |
|---|---|---|
| Proxmox | `compute`, `volume`, `load-balancer`, `server-import`, `server-media`, `load-balancer-http` | `server-import` sets `config.migration.customerFiles` (default `false`) and requires `compute` for new servers. `server-media` is off by default and [has its own qualification checks](customer-iso.md). `load-balancer-http` is a separate opt-in for tenant rules and cookie sessions. Cluster workers, volumes and balancers requested by a cluster continue. |
| Kubernetes | `kubernetes`, `kubernetes-gpu` | `kubernetes` stops new clusters only. `kubernetes-gpu` stops new GPU groups and increases to their node count or autoscaling maximum. Scaling within that maximum and upgrades still work. Neither switch installs GPU support. |
| Databases | `database` | A restore from a backup is allowed. |
| Sandbox | `sandbox`, `functions` | Separate switches. A function can still deploy, wake and scale. `sandbox` stops new turns of [coding tasks](#coding-tasks) too. |
| Ceph S3 or RustFS | `object-store` | Only new buckets are refused. |
| TrueNAS | `shares` | Existing shares stay usable. |
| PowerDNS or hosted DNS | `dns` | Existing zones keep working, including record edits and token changes. |
| Registry | `registry` | Refuse a user or cluster token only if the project has neither images nor a current or revoked customer token on this registry. If either check fails, allow the request. Build logins keep working and do not count. |

For HTTP routing, send `{"service":"load-balancer-http","offered":true}` for the Proxmox compute provider. The response reflects `config.lbHttpRouting`, which starts absent. Closing an enabled offer stores `false`; repeating the current value writes nothing, including closing a never-enabled offer. Create and connection saves cannot set the flag. Closing leaves existing traffic alone and permits removal of individual rules in their original order and removal of cookie sessions, not additions, edits or reordering. See [prerequisites and rollback](cloud-integration.md#enable-http-routing-for-tenant-load-balancers).

A refused order returns `403`, for example `Servers are not offered at this location.` This does not change `config.services`, the client menu or metering.

### A provider that is DISABLED

While the status of a provider is `DISABLED`, a request that makes or enlarges something on it answers `503` with
`This location takes no new work now.`, whatever `config.notOffered` says. This covers:

- every `POST /api/v1/project/{id}/cloud` except a `KEYPAIR`, which belongs to the account. Restores and clones into a new server or database, imports of a server, images, networks and security groups are included;
- `RETRY`, `SET_VALUES` or `UPDATE` on an app when a failed server create needs a replacement. If the provider is enabled but `compute` is not offered, these requests return `403` instead. Neither refusal queues a run. An existing run also checks before ordering a replacement, including after a project suspension, and ends as `FAILED` on refusal. Repairs that reuse the app's servers still work;
- an order of a physical server;
- `POST /api/v1/project/{id}/s3-keys` for a new key. Listing, rotating and deleting existing keys still work;
- `SET_QUOTA` on a bucket if it raises or removes either the byte limit or the object count limit, even if it lowers the other. Adding a limit to an unlimited bucket is allowed;
- the actions `CREATE_SNAPSHOT`, `CREATE_BACKUP`, `ATTACH_PUBLIC_NETWORK`, `ADD_SUBNET`, `RETYPE`, `EXTEND` and `RESIZE_STORAGE`, and `SET_HA` on a cluster;
- `RESIZE`, `SCALE_REPLICAS`, `SET_NODE_GROUPS`, `RESTORE_BACKUP` and `ROLLBACK_SNAPSHOT` when they ask for more than there is now, `SET_AUTOSCALE` of a database that turns it on or raises a maximum, and `SET_READ_ENDPOINT` with `enabled` `true`. Node groups are refused while the Kubernetes provider or the Proxmox provider of the workers is `DISABLED`.

Functions keep their `403`, and registry tokens their `409`. Reads, stop, start, detach, delete and a change to less
work as before. `ATTACH` of an existing volume also works, subject to the `diskGb` quota for the target server's
snapshots. Requests accepted before the switch and the controllers of running clusters continue: a cluster still
replaces a node and scales within the maximum it has. Once the status is `PUBLIC` or `PRIVATE` again, the next order is taken.

### Provider region — `/api/v1/admin/service`

When `config.regions` names more than one region, set `config.region` to the one the provider should use.
`POST /api/v1/admin/service` returns `400` if that choice is missing or blank. `PUT /api/v1/admin/service/{id}` checks
the merged configuration when the request includes `config.region` or `config.regions`. An unrelated edit to an
older provider still works. To resolve the ambiguity, set `config.region` or reduce `config.regions` to one entry.
Until then, changing `config.services` can change the effective region. The first region by name with the sync
service enabled wins: `compute` for Proxmox, `kubernetes` for Kamaji, `database` for managed databases,
`object-store` for Ceph S3 and RustFS, `shares` for TrueNAS and `dns` for PowerDNS and `dns-hosted`. Sandbox accepts any enabled
service. If none qualifies, the provider uses the first region by name.

**The nodes of a Kubernetes provider can have GPUs** (from v0.19.0): `PUT /api/v1/admin/service/{id}/gpu-node-groups`
(`admin:service:manage`) writes `config.cluster.gpuNodeGroups: true` where the key is absent, and nothing else. Call it once you have seen that
the services cluster runs CAPMOX `v0.9.2-pc.5` or later; the installer does ([GPU node groups](managed-k8s.md#gpu-node-groups)). The body is `{}`, or
`{"proxmoxServiceId": "<id>"}` for a provider that has to have its nodes on that Proxmox provider. The answer is `{"id": …, "gpuNodeGroups": true}`, or
`false` where an operator saved that before: it stays. `400` for another kind of provider and for one without a `cluster` block, `409` for
the provider of a managed-services installation, whose runs write the key, and for one on another Proxmox provider. A provider marked
`config.platformReplaced` is not the installation's any more: the call writes the key there as on a provider made by hand.

`PUT /api/v1/admin/service/{id}` always keeps `config.notOffered`, even if the request sends an old list. Use [New resources](#new-resources) to change it.
Omitting `config.nvidiaDriver` or `config.cluster.gpuNodeGroups` keeps the latest value, including concurrent changes. `400` for a `config.nvidiaDriver.geforce` that is neither `true` nor `false`.

**The NVIDIA driver and GeForce cards** (from v0.19.0): `PUT /api/v1/admin/service/{id}/nvidia-driver`
`{"geforce": true}` (`admin:service:manage`) sets `config.nvidiaDriver.geforce` of a Proxmox provider and nothing else, so it takes back
nothing that another save changes at the same time, and such a save keeps it. It is one switch for servers with a driver image and for node groups
with GPUs ([GeForce cards](../web/admin/src/docs/content/platform-admin/cloud/connect-a-cloud.md#geforce-cards)). The answer is the provider. `400` for another kind of
provider, a value that is not `true` or `false`, or any other key. `PUT /api/v1/admin/service/{id}` takes the key too.

<a id="credentials-of-a-provider"></a>
**A stored credential stays with its server** (from v0.20.0). If the scheme, host or port changes, the API will not reuse
a stored credential for the new address. Supply it again in the same request or, for Prometheus, clear it. Otherwise
the API returns `400`, "Enter the credential again for the new address". Changing only the path needs no new credential.

- For `config.metrics.prometheus.url` on `PUT /api/v1/admin/service/{id}` and its `/update` route, send `prometheusAuth`
  at the top level, alongside `config`. `PUT /api/v1/admin/service/{id}/metrics-config` takes the same block alongside
  `prometheus`. For each of `bearerToken` and `basicPassword`, an omitted or empty value keeps the stored credential
  and `"-"` clears it. `POST /api/v1/admin/service` also accepts this write-only block.
- For `config.apiUrl` on PowerDNS and TrueNAS providers, send `secret.apiKey` with the new address.
- For `config.apiUrl` and `config.apiUrls` on a Proxmox provider, send `secret.tokenSecret` with an address that neither
  of them has yet, and `secret.seedInventoryTokenSecret` and `secret.mediaCAPITokenSecret` too if the provider has them:
  the portal uses each token at every address of the list. Removing an address or changing the order needs no secret. The
  connection test follows the same rule. The token for [block volumes](configuration.md) (`config.csiGatewayTokenId`) goes to
  the same addresses: send it with `secret.csiGatewaySecret`, or clear it with an empty `config.csiGatewayTokenId` and call
  `POST /api/v1/admin/service/{id}/block-volumes` after the save, which makes a new one. The admin console does that. Until
  then tenant clusters cannot create or attach volumes. The old token stays in Proxmox. A save answers `409` when that
  token changed at the same moment, and so does `block-volumes` when the addresses did.
- For another host in `config.sandbox.templateRegistry`, send the `secret.registryGcPassword` and `secret.registryMirror`
  the provider has.

These routes also answer `400` for a Prometheus URL with a user name or password in it, and
for a header in `config.metrics.prometheus.headers` whose name contains `cookie`, `auth`, `token`, `key`, `secret` or `password`, in any
case: headers are not secret, every operator who can read the provider sees them. A block that is stored already keeps working.
`POST /api/v1/admin/service/{id}/metrics-test` gives the HTTP status of a refusal and not its text.

**A PowerDNS provider** is tested with `POST /api/v1/admin/service/{id}/test-dns` (`admin:service:manage`, from v0.18.0), with
its stored key, and so are the resolvers it names. It changes nothing and is not in the audit log. The answer is `version` and
`checks`, a list of `id`, `status` (`ok`, `warn`, `fail`) and `message` ([the rows](cloud-integration.md#powerdns-zones)). `400` with the reason when
the API does not answer, refuses the key or has no server of that id, and for a provider of another kind.

**A `dns-hosted` provider** (from v0.18.0) lets the projects it is attached to connect domains at Cloudflare. `config.siteZone` and
`config.credentialId` are optional and go together: the ending of the site's own names and a DNS token of the site. With them every
project can also prove a domain at any DNS host with one CNAME record. A save that sets
or changes them asks Cloudflare, with a test record at that name, and answers `400` with the reason when the token may not write there,
`404` or `409` when the token was deleted or changed during the save. A save that gives up the zone of before, by clearing it or by
naming one in another domain, and the deletion of the provider are a `409` while the proof of a certificate stands there: try again in a
few minutes. It waits for the DNS changes that run at that moment;
`config.siteDomain` (`{zoneId, name}`) then says which domain holds it and is not taken from a request. `config.provider` cannot
change from or to this kind.

**A Proxmox provider** has one region, set once, and is compared with the other Proxmox providers at a save
([the rules](cloud-integration.md#several-proxmox-clusters)). `POST /api/v1/admin/service` and
`PUT /api/v1/admin/service/{id}` (also `/{id}/update`) answer:

| Status | `errors.details.reason` | When | Send the same save with |
|---|---|---|---|
| `400` | none | a region another Proxmox provider has, `regions` or `services` with another key than `region`; a public address (offered, or still on a server) or a part of `cidrPool` that another one has; `apiUrl` and `apiUrls` that lead to two clusters; an update of `config.provider` to or from `proxmox` | - |
| `409` | `region` | the save changes the region, or adds one to `regions` or to a switch in `services` | - |
| `409` | `overlap` | VLAN tags, EVPN ASN or private public-network addresses that another one has | `"acknowledgeOverlap": true` |
| `409` | `same_cluster` | the cluster is registered already, or, at a create, a cluster did not answer | `"differentCluster": true` |
| `409` | none | a provider was added or got other addresses during the save | the same save |

The two answers stand beside `config` in the body. They are not stored, and each is an `UPDATE` event of the provider in
the audit log with `resourceMetadata.operation`. A Proxmox provider stored while another exists gets
`config.attachToNewProjects: false` when the body does not say. The server records `additionalCluster` beside `config`
at creation. It stays `true` for a further cluster even after the original cluster is removed. Older rows may omit it.

`config.guestDns` is an optional ordered array of up to three distinct plain unicast IPv4 resolver addresses. Invalid
values (including loopback and link-local addresses) return `400`. An update that omits the key keeps the current value;
`[]` or `null` clears it. New servers and load balancer appliances on networks without DHCP use these addresses if their
template has no `nameserver`; without the setting they inherit their node's DNS as before. See
[DNS servers of customer servers](cloud-integration.md#dns-servers-of-customer-servers).

**Network peering of a location** (`/api/v1/admin/service/{id}/peering`, Proxmox only):

- `GET` (`admin:service:read`) returns the saved switch (`enabled`), provider status (`providerDisabled`),
  and live checks. A disabled provider does not accept new peerings even if its saved switch is on.
  A failed Proxmox check has `ok: false` and a `reason`; failure to load the tunnel view returns an
  HTTP error. For example:

  ```json
  {"data":{"enabled":false,"providerDisabled":false,"gateway":null,"sameLocation":{"ok":true,"reason":""},
           "enforced":{"ok":true,"reason":""},"livePeerings":0,"drained":true}}
  ```

- `PUT` (`admin:service:manage`) takes `{"enabled":true}` or `{"enabled":false}`, the `gateway` of the
  next section, or both, and returns the same view. Peering starts off. Turn it on only after all replicas run v0.20.0 or later.
  Turning it on returns `409` if the provider is disabled or either check fails: `sameLocation` needs shared isolation,
  a tenant `cidrPool` and a default EVPN zone or a simple zone without a dedicated VRF on a single node;
  `enforced` checks the Proxmox firewall. When peering is enabled at a non-disabled provider, `/api/v1/init/{projectId}`
  lists `networkPeering` for this service. Turning peering off with live peerings returns `409` with their count;
  disabling the provider does not prevent switching peering off or draining it.
- `POST /api/v1/admin/service/{id}/peering/drain` (`admin:service:manage`) with `{"scope":"all"}`
  switches peering off and starts ending every active peering here in one transaction. It returns
  `202` with the same view and can be repeated. Poll `GET`: `livePeerings` includes peerings being
  removed until the firewall rules have been confirmed gone. `drained` means the switch is off and
  that count is zero, not that every established connection has closed. If a removal failed, the view
  includes `removalErrors`, a list of distinct reasons from the last attempts. A blocking datacenter
  firewall rule is identified by its position at the last check. See [troubleshooting peering removal](cloud-integration.md#network-peering-and-the-datacenter-firewall).

A committed `PUT` or drain still returns `200` or `202`, respectively, if the subsequent tunnel refresh fails.
The response keeps the saved switch, gateway, and peering count, sets `tunnelRefreshFailed: true`, and omits
`gateways`, `publicKey`, `tunnelConnections`, and `peers`. Use a fresh `GET` to verify the drain or check tunnel
status. An omitted `tunnelConnections` does not mean zero.

**The tunnel between locations.** One node of each location, the gateway, ends an encrypted WireGuard
tunnel, which Proxmox keeps. The same `GET` has for it, read live at all locations:

- `gateways`: `node`, the one node that can be the gateway (the only EVPN exit node, or the node of a
  one-node simple zone, with Proxmox VE 9.3 or later), or the `reason` why there is none.
- `gateway` (`node`, `address`, `port`, `draining`), `publicKey`, and `tunnelConnections`, the live
  peerings with other locations.
- `peers`: each other Proxmox location with `serviceId`, `name`, `state`, and where they apply `reason`,
  `where` (the service IDs at which the next step has to be done) and `handshakeAt`.

| `state` | Meaning |
|---|---|
| `not_set_up` | `where` has no gateway yet |
| `overlap` | the address ranges do not allow a tunnel, `reason` says which |
| `command_needed` | run the command at `where`: a key is missing, or the saved tunnel or its firewall rules differ from what is set |
| `apply_needed` | the saved tunnel does not run at `where` yet |
| `connected` | one end had a handshake within three minutes |
| `no_answer` | no such handshake, or a location or its address ranges could not be read (`reason`) |

To connect two locations:

1. `PUT {"gateway":{"address":"203.0.113.10","port":51820}}` at each, with the IPv4 address and UDP port
   that the other one sees. `409` names a conflict with a location that has a gateway already. An
   address or port that cannot be used is a `400`.
2. `POST .../peering/command` (`admin:service:manage`) at each. It writes the firewall rules that close the
   tunnel, reads them back, and answers `{"script","complete"}`. Run the script as root on the gateway
   node. Proxmox makes the key there, so `complete` is `false` while another location has none: run the
   command there, then get this one again and run it once more. If the rules are not in place or not
   enforced there is no script. A location with a conflict is left out; one that is connected already
   stays as Proxmox has it, with its former address and port. When settings of a location change during the
   check the answer is `409`: try again. While the rules are written, a save of a Proxmox provider waits.
3. `POST .../peering/apply` (`admin:service:manage`) at each. It checks the rules again and runs one SDN
   apply, which reloads the location's network configuration. It answers when Proxmox is done; `GET`
   shows `connected` once the locations reach each other. An ordinary network change of a customer also
   starts a saved tunnel. That opens nothing: the rules were there before.

While another network change runs, command and apply answer `409` with `Retry-After`. The command also
loads a guard on the node that keeps this traffic inside the tunnel. The portal cannot read the guard:
run the command again to check it. The command stops without a change when the cluster firewall does not
have the rules that close the tunnel, as after the gateway was taken away: get it again from the portal then.
It looks at the rules once more before it connects a new location. If they went away meanwhile, only the
locations without rules are left out. If they cannot be read, what was connected stays connected.
Once a minute the portal restores missing rules of an existing tunnel, also for a peer that is no location of
the portal any more. It changes nothing while the fabric `pcwan` has parts that the command did not make.

A gateway is never edited. `{"scope":"locations"}` at `drain` ends the peerings with other locations and
accepts no new ones (`gateway.draining`); sending the same `gateway` again ends the draining. Another
gateway, or `null`, is `409` until `tunnelConnections` is zero and the tunnel is gone from the node, saved
and running. It is `503` when Proxmox does not answer.

An ordinary provider save cannot set or clear `config.network.peering`. With live peerings or a
configured gateway, deleting the provider or changing its pool, isolation, default zone or that
zone's settings returns `409`. Drain first, wait for `drained: true` and remove any gateway.

**Before returning to an older release** after using peering, drain every location and wait for
`drained: true` at each one before stopping the replicas. An older release can otherwise reuse an
address range while a rule still permits access. Drained connections do not return automatically.

**Peer fence** (`/api/v1/admin/service/{id}/peer-fence`, Proxmox only):

- `GET` (`admin:service:read`) returns `serviceId`, `current` (saved CIDRs), `proposed` (the full
  replacement), `unfenced` (proposed ranges not covered by the saved rules) and `warnings` (including
  skipped ranges and why). Empty lists are omitted. With no peer and no saved list, `data` is `null`.
- `PUT` (`admin:service:manage`) takes one field, `confirmPeerBlockedCidrs`. Send the exact `proposed`
  array in order. The portal checks again and replaces **only this provider's**
  `config.network.peerBlockedCidrs`. A mismatch returns `409` with the new `errors.details.peerFence`;
  review it before sending a new request. A missing or null field is a `400`. Send `[]` to remove the
  list, even after deleting the last peer. Run a provider sync to apply either change.

On Proxmox provider create and update, `config.network.blockedCidrs`, `sandboxCidrs` and `peerBlockedCidrs`
are arrays of IP addresses or CIDR strings (IPv4 only for `sandboxCidrs`). A bare address means one host.
A new or changed malformed list returns `400` naming the field. An unchanged legacy value is reported in
`configNotes` and the Network step of Platform setup. An ordinary save validates but does not write
`peerBlockedCidrs`. Neither that save nor an
installation change updates a peer list. The installer's `config.installerNetwork` supplies `platformCidrs`,
`loadBalancers`, `ingress` and `sandboxIngress` for the [proposal](cloud-integration.md#several-proxmox-clusters).
During HA handoff, `ingressAddresses` adds the active public ingress addresses. Peer firewall proposals protect
these addresses, installation saves reject new ranges that overlap them, and `config.platformAccess.cidrs`
cannot include them. `configNotes` of `GET /api/v1/admin/service/{id}` of a Proxmox provider names each stored Platform
address that a later change made overlap such a range and that is therefore not applied. Sites without `ingressAddresses` still use the legacy `ingress` address.

`config.proxmoxServiceId` of a `dbaas`, `ceph-s3`, `rustfs` or `truenas` provider names the Proxmox provider it belongs
to; an id that is no Proxmox provider is a `400`.

`config.platformInstallationId` is set by managed-services runs: a create with it is a `400`, an update ignores it.
`DELETE /api/v1/admin/service/{id}` of a Proxmox provider that another provider names is a `400`, and so is one that
still has [ISO files](customer-iso.md#operator-site-catalog), the official catalog included. While a reverse zone is being
checked or changed, a delete of a Proxmox or PowerDNS provider, a save of a PowerDNS provider and a save that changes the
network settings of a Proxmox provider answer `409` at once: try again in a minute. A delete also answers `409` when a save changed `config.provider` at the same time.

### Managed Vault preparation

`POST /api/v1/admin/platform/installations/{id}/vault/prepare` takes `rev`,
`confirm` (`PREPARE FRESH VAULT <installation ID>`), and `vault` settings. It
requires an interactive operator session with service management permission.
It prepares a fresh namespace; it does not bootstrap Vault or activate a
listener. `POST .../vault/prepare-claim` then makes the disk claim of each voter.
`vault.replicas` is `1` or `3` and cannot change later. With `3` the answer has
`replicas: 3`, and `continue` starts the second and the third voter in the phase
`joining_voters` ([Three voters](managed-vault-raft-claim.md#three-voters)).

`POST /api/v1/admin/platform/installations/{id}/vault/continue` takes
`operation`, the ID from the answer of `prepare`, starts the voter and enrolls it. It
answers `200` with `phase` and, while it waits for the cluster, `waiting`. Send
the same request again until `phase` is `awaiting_custody`; it resumes and never makes a
second disk or new keys. A `409` carries the reason. The phases and checks are in
[From a prepared Raft claim to an enrolled voter](managed-vault-raft-claim.md).

Before the onboarding phase is `running` or later, `PUT /installations/{id}` and an Apply
answer `409 vault_preserved` with the phase and the next action. After it they
work as on any platform, with these exceptions, also `409 vault_preserved`: a
changed `spec.vault` (an omitted one is kept), `deleteData` and an open
recovery case. A Remove needs the Vault withdrawn and exported
([how](managed-vault.md#remove-a-platform-that-has-a-vault)). See [settings and Apply](managed-vault.md#settings-and-apply-with-a-recorded-vault).

`POST /api/v1/admin/platform/installations/{id}/vault/abandon` takes `rev` and
`confirm` (`ABANDON VAULT <installation ID>`) and removes a Vault that was never
published, with its disk, from any phase. It answers `200` with `phase` and
`waiting` like `continue`; send the same request again until `phase` is
`abandoned`. A `409` says what it will not delete, or that the Vault was
published. See [Abandon an onboarding](managed-vault-raft-claim.md#abandon-an-onboarding).

Under `/api/v1/admin/platform/installations/{id}/vault` the operator goes on from there:

| Request | Body and answer |
|---|---|
| `GET` | Service read permission. `phase`, `next` (what the phase needs), `noNewData` (`gate`, `read` and `at`, only while the last measurement found no room: reads go on, [new data is refused](managed-vault.md#a-request-is-refused)), `rev`, `operation`, `sealId`, `workload`, `continuity`, `backup`, `custody`, `lastExport`, `recovery`, `certificates` (`expiresAt`, `warn` from 60 days before it, `renewing` while a renewal is not finished), `providerId` and `metering` (`false`: this portal records no Vault usage, so nothing is charged whatever the rate). No key, login or challenge. |
| `GET /voters` | Service read permission. `voters`: for each one `name`, `machine`, `host`, `leader`, `ready`, `voter` and `healthy`, read from the cluster and the active voter now. `409` when the active voter does not answer, or while a recovery case moves Vault to new disks. |
| `POST /voters/restart` | No body. Three voters only: brings them to the applied chart, one at a time. `200` with `phase` and `waiting`; send it again until `phase` is `voters_current` ([Three voters](managed-vault.md#three-voters)). |
| `POST /certificates/renew` | No body. Renews the private certificates of the voters, the private edge and the portal, also when they have ended. `200` with `phase` and `waiting`; send it again until `phase` is `certificates_current` ([Private certificates](managed-vault.md#private-certificates)). |
| `POST /custody` | `recipient` (one armored OpenPGP public key) and `fingerprint` (its full one). `200` is the encrypted recovery kit as a file. While a kit waits for its answer, a new one needs `confirm`: `REPLACE RECOVERY KIT <installation ID>`. |
| `POST /custody/confirm` | `answer`, the challenge inside the kit. `200` has `recipient`, `kitSha256` and `confirmedAt`. |
| `POST /snapshot` | No body. `200` with `running: false` when the snapshot is verified, `202` with `running: true` while it goes on. |
| `GET /export` | `200` is a tar stream with the trailer `X-Checksum-Sha256`: the journal, `sealed.snap` and `manifest.json` with `snapshot`, `snapshotJournal` (the journal head at the time of the snapshot) and `journal` (the head at the export). A stream that is cut off leaves no receipt. |
| `POST /withdraw` | `rev` and `confirm` (`WITHDRAW VAULT <installation ID>`). Takes a published Vault out of service for a Remove, then answers like `/snapshot`. `/publish` undoes it. |

All but the two reads of the status and the voters need an interactive operator session with service management
permission, maintenance and the audit log, and write their own audit events. A
`409` carries the reason. See [the operator guide](managed-vault.md#vault-status).

Omit `vault.native` to leave the separate workload listener off. To select it
for the completed installation, supply:

| `vault.native` field | Value |
|---|---|
| `publicAddress` | A free workload MetalLB IPv4 VIP, separate from `vault.address`; workload DNS for `vault.host` must point here. |
| `portalAddress` | A distinct IPv4 address that reaches the dedicated portal mTLS listener on port 9446. |
| `portalHost` | The DNS name on that portal listener's server certificate, different from `vault.host`. |
| `publicCertificateSecret` | Workload `vault` Secret containing `tls.crt` and `tls.key` for `vault.host`. With `vault.tls`, name the one the portal prepares: `bao-<installation ID>-public-tls` ([public TLS](managed-vault-public-tls.md)). |
| `edgeClientTrustSecret` | Seed `pc-platform` Secret containing the dedicated edge client signing pair and portal CA. |
| `tlsSecret` | Name of the immutable Secret that enrollment mounts on the edge. Private edge, voter, seal and bootstrap names are reserved; use a fresh name for a replacement bundle. |

Send only distinct Secret **names**, not certificates, keys or trust data.
See the [workload chart](../deploy/charts/proxcloud-vault/README.md#separate-workload-edge-off-by-default)
and [portal listener](../deploy/charts/proxcloud/README.md#optional-private-listener-for-enrolled-vault-edges).

### Managed Vault edge enrollment

`POST /api/v1/admin/platform/installations/{id}/vault/enroll-native` requires
an interactive operator with `admin:service:manage`, maintenance enabled
and the [native TLS inputs](../deploy/charts/proxcloud-vault/README.md#enroll-or-renew-the-native-edge).
Use the installation's current revision and the selected bundle name:

```json
{"rev": 7, "tlsSecret": "vault-edge-tls-1", "confirm": "ENROLL VAULT EDGE pi-0123abcd vault-edge-tls-1"}
```

The optional `ui` (`true` or `false`) turns the
[browser console of OpenBao](managed-vault-public-tls.md#the-browser-console)
on or off. Without it, the setting stays. A change needs a new bundle name and
then a restart of the voters; `true` also needs the sign-in with OIDC.

`confirm` must name the installation and the exact `tlsSecret`. Do not send
UIDs, fingerprints, certificates or keys. The portal creates an immutable
bundle, then checks Argo CD sync, the admitted Deployment, Service, policy,
configuration and recorded namespace before accepting the client leaf.

- `204`: enrolled. For renewal or a chart change, repeat with a fresh bundle
  name. The old Secret is retained, not updated in place.
- `202`: rollout pending. Refresh the revision and repeat with the same
  name after sync. Native access stays closed until verification succeeds.
- `409`: inspect the installation, certificate sources and sync status. A
  conflicting Secret without a recorded creation UID is never adopted.
- `503`: maintenance or audit unavailable. Inspect state before retrying.

### Managed Vault recovery

All four routes need an interactive operator with `admin:service:manage`,
maintenance enabled, and an enrolled Vault. The steps and phases are in
[Restore a snapshot on a new disk](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk).

`GET /api/v1/admin/platform/installations/{id}/vault/recovery` changes nothing:

| Field | Value |
|---|---|
| `rev`, `clusterId` | The installation's revision and the recorded Vault cluster. |
| `snapshots` | Verified snapshots that a case can restore, the newest first: `takenAt` and `bytes`. |
| `projects` | IDs of the projects with a namespace in this Vault. |
| `phase`, `caseId`, `waiting` | The open case. `phase` is empty when there is none. |
| `selected`, `closedAt` | The snapshot of the case and when Vault was closed. What was written between the two is lost. |
| `review` | IDs of the projects that a restore left closed for a review. |
| `last` | The case that ended last: `caseId`, `snapshot`, `closedAt`, `openedAt` and `abandoned`. |

`POST /api/v1/admin/platform/installations/{id}/vault/recovery` opens a case and
**closes Vault for every project**. It needs `rev`, `snapshot` (a `takenAt` as it
was returned), `kitChallenge` (the `challenge` in the recovery kit) and `confirm`
(`RESTORE VAULT <installation ID> FROM <snapshot>`). `portalUntouched` and
`journalUntouched` are optional and `false` by default.

`POST /api/v1/admin/platform/installations/{id}/vault/recovery/continue` takes
`caseId`. Send it again until `phase` is `finished`. At `target_ready` it starts
the restore in the background, and at `taking_backup` the last snapshot, after
which Vault opens. With three voters it also starts the second and the third one,
in the phase `joining_voters`
([Three voters](managed-vault-recovery-fence.md#three-voters)).

`POST /api/v1/admin/platform/installations/{id}/vault/recovery/abandon` ends a case
without a restore while the old voter still runs. It needs `caseId`, `confirm`
(`ABANDON RECOVERY OF VAULT <installation ID>`), and `portalUntouched` and
`journalUntouched`, both `true`. `phase` is `finished` when Vault is open again.

The `POST`s answer `200` with `phase`, `caseId` and `waiting`, `400` for a
missing or wrong field, `409` with the reason, and `503` when maintenance or the
audit log is unavailable. The audit log records `VAULT_OPEN_RECOVERY`,
`VAULT_CONTINUE_RECOVERY`, `VAULT_RESTORE`, `VAULT_CUTOVER` and
`VAULT_ABANDON_RECOVERY`, never the challenge.

### Operator billing configuration

`GET /api/v1/admin/billing/configuration/current` (`admin:billing_config:read`)
returns the editable default configuration, or the first by ID if no default is
marked. `data.baseCurrency` is the editable document's stored value.
`data.effectiveBaseCurrency` is read-only and names the currency of the first
configuration by ID, which applies to prices and bills even if the default shows
another currency. Without a configuration the response has no `data`.

`PUT /api/v1/admin/billing/configuration/{id}` (`admin:billing_config:update`)
accepts the exact nonempty currency code already stored on that document, even
if an older release saved a spelling no longer accepted. New values must be
supported currency codes (`400` otherwise); changing the effective currency
while it is in use still answers `409`.

`PUT` and `POST /api/v1/admin/billing/configuration` answer `400` and name the
field when a value has the wrong type, such as a number for `address.zipCode` or
`company.uen`. Nothing is stored then.

### Platform setup — `/api/v1/admin/setup`

Operator console surface for bringing a new install to its first tenant.

**Defaults.** `GET /api/v1/admin/setup/defaults?serviceId=` previews, and
`POST /api/v1/admin/setup/defaults` applies, the documents an install needs
before tenants can use a Proxmox provider. They are the files in `deploy/seed`,
compiled into the API (`deploy/seed/seed.go`), so no checkout and no
`seed-operator.py` run is needed. `seed-operator.py` is unchanged and still
works; unlike it, this route never updates a document that exists.

| Item | What an apply adds | Permission to apply |
|------|--------------------|---------------------|
| `flavors` | The default flavors whose slug is not in the catalog | `admin:service:manage` |
| `pricePlan` | The public rate card, enabled, when no enabled PUBLIC plan exists | `admin:price_plan:manage` + `admin:billing_config:read` |
| `quota` | The default project quota limits the provider does not set yet | `admin:service:manage` |
| `region` | The provider's region row in the platform configuration | `admin:platform_config:update` |

`flavors` and `pricePlan` need no provider. `quota` and `region` need
`serviceId` (a Proxmox provider) and answer `blocked` without one.

The preview needs all four reads (`admin:service:read`,
`admin:price_plan:read`, `admin:platform_config:read`,
`admin:billing_config:read`) and changes nothing:

```json
{"data": {"currency": "USD", "items": [
  {"id": "flavors", "state": "todo", "message": "3 of the 3 default flavors are missing", "preview": [{"slug": "s1-small", "vcpus": 1, "ramMb": 1024, "diskGb": 10}]},
  {"id": "pricePlan", "state": "todo", "message": "…", "preview": {"currency": "USD", "plan": {"name": "Public rate card", "enabled": true, "accessMode": "PUBLIC"}, "rules": []}},
  {"id": "quota", "state": "blocked", "message": "Needs a Proxmox provider (serviceId)"},
  {"id": "region", "state": "blocked", "message": "Needs a Proxmox provider (serviceId)"}
]}}
```

`state` is `todo` (an apply would write `preview`), `done` (nothing to add) or
`blocked` (the message says what is missing). `preview` is exactly what an
apply would write for the item.

The apply body is `{"serviceId": "…", "items": ["flavors", "pricePlan", "quota", "region"], "confirmRates": true}`.
`items` is required. Unknown fields and unknown items are refused with `400`.
It answers one result per requested item, with `state` `created`, `skipped`
(nothing was missing) or `blocked`.

- **Create-only.** An apply adds what is missing and never changes or deletes a
  document that exists. Applying twice leaves the same documents. One
  transaction under one advisory lock does the whole apply, so two operators
  applying at once get one price plan, and an apply that fails writes nothing.
- **Rates need a confirmation.** The plan is created enabled, so its rates are
  billed from the next charge run. `pricePlan` is refused with `400` unless the
  body carries `"confirmRates": true`. Show the previewed rules to the operator
  before sending it. The rates are amounts in the effective base currency
  (first billing configuration by ID, not the editable default). The preview says
  so when that is not the currency they were written
  in (USD), and refuses (`blocked`) when no base currency is set.
- **One public plan.** Every enabled PUBLIC plan is billed, so the default plan
  is skipped when one exists, whatever its name. With `serviceId`, only a plan
  that applies to that provider (no `serviceProviders`, or one naming it) counts:
  when every enabled PUBLIC plan is scoped to other providers the item is
  `blocked`, because the unscoped default would bill those a second time. Add
  the provider to one of those plans, or add a plan scoped to it. A plan with the
  default's name that is disabled or not public blocks the item instead of
  getting a twin.
- **Rules.** The plan gets the rules for `instance`, `instance_traffic`,
  `volume`, `floating_ip`, `image`, `media`, `server_snapshot` and `server_protection`.
  For existing plans, add one hourly `media` rule named `Project ISO storage`
  on `size_gb` at the image rate for [confirmed project ISOs](customer-iso.md#storage-charges).
  GPU rules are added only when a Proxmox provider maps GPUs (`config.gpus`),
  the `share` rule only when a TrueNAS provider exists, the `bucket` rule only
  when an object-store provider exists, the `registry` rule only when a
  container registry provider exists, the `runner` and `runner_standby` rules
  only when a provider is approved for GitHub runners. The Kubernetes, database and sandbox
  rules of the file are not applied here. Rules are not added later to a plan
  that exists: after adding GPUs or a share provider, add those rules under
  System → Price plans, and check `GET /api/v1/admin/service/{id}/unpriced-flavors`.
- **Quota.** The stored default quota wins: only limits it does not set are
  added (a limit stored under a legacy key such as `instances`, or set to `-1`,
  counts as set), and the per-model `gpu` limits are kept.

**Status.** `GET /api/v1/admin/setup/status?serviceId=&live=1` says how far
the install is from its first tenant, for the Dashboard card and the setup
page. It needs the same four reads as the defaults preview and changes nothing.
`serviceId` names a Proxmox provider (`404` when there is none, `400` for
another type); without it the first Proxmox provider by name is used, and with
none saved every step that needs one is `blocked`.

```json
{"data": {"serviceId": "svc-1", "live": false, "seedUrl": "https://api.example.com", "steps": [
  {"id": "connect", "state": "done", "summary": "Provider lab is saved", "items": [{"id": "provider", "state": "done", "message": "Provider lab is saved"}]},
  {"id": "catalog", "state": "todo", "summary": "No flavor in the catalog: tenants cannot create a server", "items": []}
], "restoreOnlyDatabaseEngines": [], "unpricedDatabaseEngines": ["mariadb"]}}
```

`unpricedDatabaseEngines` (v0.18.0) lists the engines that managed services can sell (today `mariadb`) and of which a version that
customers could create has no rule in an enabled public price plan for the databases provider: its databases would be billed as zero. The
versions are those of the provider's entry without the ones out of support, or 11.8 while there is no entry. The rule of the autoscale
fee alone does not count. Before that provider exists, only plans for every provider count. `[]`: each has a rule. `null`: not
checked. `restoreOnlyDatabaseEngines` (v0.18.0) lists those of which the entry names only versions out of support: they are there for
restores, and nobody can create a database, also while the engine is on sale. Both are in no step and change no state.

The steps, in order: `connect`, `network`, `storage`, `templates`, `catalog`,
`golive`, `managed`. `managed` is optional and read from the database only: the
phase of the provider's managed-services installation (`todo` with the switch
off, without an installation, for a draft or a removed one; `attention` during
a run and after a failed one; `done` when ready). It is computed after `golive`
and is not one of its inputs. An item's `state` is `done`, `attention` (works, but look at it),
`todo`, `blocked` (needs another step first) or `unknown` (could not be read).
The worst item decides the step's state and its `summary`; a `blocked` item
makes the step `todo`, and a step is `blocked` only when it cannot start.

The `storage` step includes `backupStore` when `config.backupStorage` is set. It reports `attention` if the last
detection does not show a shared store that accepts backup content and is active on at least one node. This warning
does not block go-live.

- **Public prices.** `catalog` includes one `attention` item (`unpriced:<serviceId>`) per Kubernetes, database,
  object storage or container registry provider without a price rule for `kubernetes_cluster`, `database_cluster`,
  `bucket` or `registry` respectively. A Proxmox provider offering `server-media` is checked for a `media` rule.
  This includes PRIVATE providers and standalone stores, even without a saved Proxmox provider.
  Only DISABLED providers are skipped. An enabled PUBLIC plan must cover that service ID or be unscoped. Any time
  unit counts. The rule must price `existence` or a numeric resource attribute with at least one tier. A price of
  zero counts. Filters on `service_id` and `region` must match the provider. Other filters, such as `engine`, do
  not exclude a rule. A single rule clears the warning even if some variants still run free. Adding a paid rule
  later also charges matching earlier usage in the open billing cycle, except for `registry`, where the time without a
  price stays free. The warning does not affect `golive`.
- **Without `live`** only the database is read: the provider, its
  `cidrPool` and default zone, storage detection, profiles and the default
  profile, flavors and the flavors no rule prices, the enabled PUBLIC plans
  that apply to the provider and their `instance` rules, the default quota
  (`done` only when it sets every limit the defaults item would add, so a quota
  with only per-model `gpu` limits is `todo`), the region row, the business name, address and country of the billing
  configuration, and the attach policy or project bindings. Rows are not counted: the Compose seed
  writes the billing and platform configuration, and a fresh install shows no
  step done. `templates` is `unknown` unless the provider configuration pins a
  template.
- **With `live=1`** the cluster is asked too: the connection test, run as
  `POST /admin/service/proxmox/auth?checks=all&externalServiceId=` runs it for
  a read-only caller, every row as an item with the row's id (`ok` is `done`,
  `warn` is `attention`, `fail` is `todo`); the nodes with an active `import`
  store; the published OS images; and the imported templates by lifecycle
  state. `zone`, `cidr-pool`, `network-cidrs`, `frr`, `public-networks`, `store-reach`, `other-clusters` and `tenant-dns` go to
  `network`, `storage-profile`, `import-store`, `boot-iso` and `csi-vmid` to `storage`,
  from v0.19.0 the rows `kubernetes-gpu:…` to `managed`, every other row to `connect`. A row that asks what a database item asks
  takes that item's place and id: `zone` the item `zone`, `cidr-pool` the item `cidrPool`,
  `storage-profile` the item `defaultProfile`. A cluster that does not answer
  is a failed `connect` item, not a failed request, and the database items stay.
- **Go live** waits for `connect`, `network`, `storage` and `templates`
  (`blocked` until none is `todo`). While one of them is `unknown` (without
  `live`, `templates` is unless a template is pinned) go live is `unknown` too,
  not `todo`: ask again with `live=1` before turning on the attach policy.
  Without `live`, `connect` is `done` once the provider is saved; only `live=1`
  runs the connection checks. An open catalog and a job scheduler that is
  off (`PROXCLOUD_JOBS_SCHEDULER_ENABLED`) are `attention` items: they block
  nothing. An attach policy that is on while steps are open is `attention`.
  For an additional cluster, `golive` reports `projects` instead of `attachPolicy`. This item is done once a project
  is attached. Setup runs `POST /api/v1/admin/job/external-service/sync?serviceId=...` before offering projects.
  The full sync returns `202` with `data: {serviceId, ready}` for the requested provider. Only this run's storage,
  firewall, network and inventory checks count. A skipped provider or one with Compute off is not ready.
  Without `serviceId` the response is still an empty `202`. Setup leaves automatic attachment unchanged.
- **Server seeds.** `network` has the item `seeds`: `done` once the operator
  chose how servers get their seed, that is `config.metadata.forceIso` is
  `true`, or is `false` with a seed URL, or `config.metadata.url` is set;
  `attention` otherwise, saying that servers on a DHCP network fetch their seed
  from the API base URL unless ISO seeds are on, and must reach it and trust its
  certificate. With no seed URL at all it stays `attention`, `forceIso: false`
  included, and says every seed goes on an ISO. It never
  holds go live back, and nothing is probed: only the operator knows what tenant
  servers reach. `seedUrl` is where a URL seed is fetched from:
  `config.metadata.url`, else the API's own base URL
  (`PROXCLOUD_SELF_API_BASE_URL`); `""` means none, so every seed goes on an ISO
  ([Server seeds](cloud-integration.md#server-seeds)).

### GitHub runner site preparation — `/api/v1/admin/runners/prepare`

`POST` requires both `admin:service:manage` and `admin:cloud_resource:manage`.
Send `serviceId` (Proxmox provider), `nodes` (1–64 distinct online node names),
`cidr` (a dedicated private IPv4 network, /16 through /30) and `gateway` (a
usable address within it). See [runner preparation](github-runners.md#prepare-a-runner-site).

`200` returns `data` with the provider `id`, `pool`, `zone` and `vnet`. It
confirms the objects and the runner network on every listed node, not
qualification. `400` means a missing or unknown field, `403` insufficient
permissions, `404` unknown provider, `409` a busy lock, unsafe apply, conflicting
or unverifiable configuration, a missing Proxmox right (with the command that
grants it), a missing SDN directory or a node without the runner network, and
`503` an unavailable service or a failed step, which the message names. Retry
the same request after correcting the cause.

### GitHub runner site record — `/api/v1/admin/runners/site-draft`

`POST` requires both `admin:service:manage` and `admin:cloud_resource:manage`. It
works while the runner controller is off, reads the provider, Proxmox and the
template receipts, changes nothing and approves nothing. Send `serviceId`, `nodes`, `cidr`,
`gateway`, `resolver`, `deny`, `poolLimit`, `siteLimit`, `maxCreating`,
`organizations` and `cases` (`id`, `result`, `reviewRef`, `measuredAt`,
`validUntil`). See [the example](github-runners.md#draft-the-site-record).

`200` returns `data.problems`, a list of `{check, message}` that names each failed check
and its remedy. When it is empty, `data.siteFile` is the content of the private
site file and `data.commitment` the string for the operator's approvals file. The
answer holds no credential of the provider. `400` means a missing or
unknown field, `403` insufficient permissions, `404` an unknown provider and
`503` a portal without a database or Proxmox support.

### GitHub runner slot — `/api/v1/admin/runners/slots/{id}`

`DELETE` requires both `admin:service:manage` and `admin:cloud_resource:manage`. It gives
back a slot from `data.unproven` of `GET /api/v1/admin/runners/fleet`: its clone was asked for
more than ten minutes ago and no VM was ever seen. Look in Proxmox first
([how](github-runners.md#a-slot-whose-vm-was-never-seen)); nothing is changed there.

`200` returns `data.id`. `403` means insufficient permissions, `404` an unknown slot, `409` a slot
that is not in that list or that the controller works on right now, and `503` an unavailable database.

### Managed-services platform — `/api/v1/admin/platform`

**BOM.** `GET /api/v1/admin/platform/bom` answers the platform bill of
materials this release carries (`deploy/platform/platform-bom.yaml`, compiled
into the API; [ADR 0009](adr/0009-managed-services-platform-lifecycle.md)):
`release`, the Kubernetes version and node image, the seed image and k3s
release with their sha256, the Cluster API providers, the tenant charts, and
every component with its cluster, wave, namespace, node group and chart
(`repo`, `name`, `version`, `digest`). `sha256` is the hash of the file, the
key a run records it by. It needs `admin:service:read` and changes nothing.
With `?sha256=<hash>` it answers the BOM with that hash that the release
carries, its own or the one of an earlier release from 0.8.0 on
(`deploy/platform/previous/`), which a platform that release installed stays
on; `404 bom_unsupported` when the release carries none with that hash.

For Function builds, `images.buildpacksBuilder` and `images.buildpacksRun` are
both absent or both present as `repository:version@sha256:<manifest digest>`.
They identify the mirrored linux/amd64 pair, not whether a site offers Buildpacks.

The file pins exact versions only. A digest is the chart's OCI manifest
digest, or for an `https://` repository the `digest` of that version in its
`index.yaml`. A `-dev` release (main) may carry `pending` digests for
the project's own packages and for a chart at a moving `0.0.0+` version
(today none: the third-party charts come from
`ghcr.io/mutex-solutions/charts-mirror` at exact versions, and a chart of
that mirror may never be `pending`); the validation refuses `pending` and
`0.0.0+` in any other release. A run imports the BOM's two images and builds the
seed from it; nothing else installs from the BOM yet.

**Installations.** With `PROXCLOUD_PLATFORM_ENABLED=true` (default off; off,
these routes answer `404` with `errors.details.code` `platform_disabled`) an
installation records what "Enable managed services" builds on one Proxmox
provider (`internal/platformlife`, collection `platformInstallation`, one per
`serviceId`). Reads need `admin:service:read`, everything else
`admin:service:manage`. Refusals carry `errors.details.code` and, where there
are several, `errors.details.problems`.

- `POST /installations/{id}/github-builds/manifest`: start GitHub.com builds
  App registration. No request body. Returns `{manifest, state}`; submit the
  serialized manifest as a form field named `manifest` to
  `https://github.com/settings/apps/new?state=<state>`. The server supplies the
  callback addresses and a public App with read-only Contents and no webhook.
- `POST /installations/{id}/github-builds/manifest/return`: exchange
  `{code,state}` for a checked, sealed App registration. Returns the public
  integration DTO, never either secret. Both endpoints also require
  `admin:integration:manage` and an interactive operator session. State is
  valid for 15 minutes, scoped to the operator and this installation, and
  consumed before exchange. A duplicate App returns 409. Registration does
  not change installation settings or launch Apply. Read existing public
  registration with `GET /api/v1/admin/integrations/type/GitHubApp`
  (`admin:integration:read`).
- `GET|POST /installations`: list; create `{name, serviceId, provisionedBy?,
  layout?, preset?, spec}` in phase `draft`. `preset` (`homelab`, `standard` or `custom`; also on the PUT of an
  installation that is not installed yet) fills what
  `spec` leaves out before the checks and is not stored: sizes, counts, the three node groups, the control plane's
  node (the seed's) and its count (`standard`: 3 where the installation's release builds three, else 1). From v0.20.0
  `homelab` and `standard` default `controlPlane.cores` to 4 per machine. Explicit and saved sizes do not change. For
  `homelab` with every machine of the spec on one node and no bridge named, the preset selects a `routed` network on the vnet
  `pcplat0` ([the table](managed-services.md#presets-and-the-control-plane-count)). An unknown preset is a
  `400 invalid_installation`. On an installed platform a preset other than `custom` is a `409 fixed_fields`
  (below). `spec` has `pveApiUrl`, `storage {boot,
  iso, import}` (import defaults to the provider's `importStorage`), `network
  {mode, bridge, vlan, prefix, gateway, dns[], mtu}` (`mode`: `bridge`, also what a spec without it means, or
  `routed`, where `bridge` names a vnet the install makes and every machine is on one node; `vlan`: 1 to 4094, mode
  `bridge` only, and only with a BOM whose cluster chart is 0.1.14 or newer), `seed {mode, pool, node, address,
  cores, memoryMiB, diskGiB, sshKeys[], apiSources[]}`, one cluster `{name,
  roles, endpoint, nodeRange, metallbRange, controlPlane, nodeGroups[], etcdMembers?}` with
  exactly the groups `system`, `kamaji` and `dbaas` (each `{name, nodes[], count, cores, memoryMiB, diskGiB,
  autoscale}`), `nodeImage {mode,
  templates}`, and from v0.9.0 the optional `tenants {attach}`: who gets the two providers, `all` (the projects that
  exist and every new one), `new` (new projects only) or `none`. A spec without it means `none`, as before v0.9.0,
  and stays valid. Stage 10 of a run applies a choice once, when it differs from `status.tenantsAttach` (the one
  applied last): the attach policy of both providers, and for `all` one bulk attach of every project per provider.
  The object storage provider follows the same choice with a record of its own, `status.objectStoreAttach`.
  A create or a PUT whose spec says `all` also needs `admin:project:update` (`403` otherwise), as the bulk attach
  does. `status.kubernetesOffered` lists the Kubernetes versions that were offered on the Kubernetes provider: a run
  offers a version once.
  From v0.17.0 `autoscale {enabled, min, max}` on a node group, on `spec.sandbox` and on `spec.sandbox.system` lets the
  group run between two numbers of machines ([managed-services.md](managed-services.md#node-autoscaling)). `count` is
  not read while `enabled` is true. A PUT that leaves the object out keeps the stored one; off is `{"enabled": false}`.
  `min` is at least the number of the group's `nodes`, and the address ranges must hold every group at `max` with one
  spare per group and node. It needs cluster chart 0.2.0 or newer in the installation's BOM. Each is a `400
  invalid_installation` otherwise. A run records what it built: `status.clusters[].autoscale` and
  `status.sandbox.autoscale` (separate sandbox cluster) map a group to `{min, max, nodes, memoryMiB, cores, ready}` (a group switched off
  again stays, with its count as both; `nodes` are the nodes the two were split over, comma-separated; `ready`, on `kamaji` only: every hosted control plane states the memory it needs, so
  the group may shrink), and `autoscaler: true` beside each once the cluster has had such a group.
  `status.clusters[].announcers` are the node groups whose machines answer for the load balancer addresses, as the last
  run named them; absent: every machine. A plan has one row
  `autoscale/<group>` per change, with `blocking` when the site does not allow it (more machines run on a node than its
  share of the new maximum, customer clusters on an older chart, a `kamaji` group too small for its control planes).
  From v0.17.0 `etcdMembers` (`3`, also when it is left out of a new installation, or `1`) is the number of members of the etcd that holds the
  state of the tenant clusters ([managed-services.md](managed-services.md#three-members-of-etcd)). A PUT that leaves it
  out keeps the stored value. `1` is a `409 fixed_fields` once the store has more. `status.etcd` is what runs built:
  `{members, machines, nodes, existing, critical, clusterId, memberIds[], snapshot {takenAt, revision, hash}, paused[], certsEnd}`. `members` is what a run asked for, written before
  they are there; `machines` and `nodes` are on how many machines and Proxmox nodes three members ran when a run last ended the step, and are absent before that. `critical`: a
  run stands between two voting members and three. `paused` are the tenant control planes (`<namespace>/<name>`) that a
  stopped run left unchangeable until a Retry, and the one it was at, whose settings can be corrected. `certsEnd` is when etcd's certificates end.
  `status.tenantsBaselineAt` is when an upgrade noted the tenants that were down before it: one made later does not
  hold it.
  The optional `access {argocd {address, sources[]}}` gives the platform cluster's ArgoCD (never the seed's) an
  address: `address` is one IPv4 inside the cluster's `metallbRange`, `sources` 1 to 16 IPv4 CIDRs, none `/0`; both or
  neither (`400 invalid_installation` names the field). It is not a fixed field: a PUT may set, change or leave it
  out on an installed platform (a spec without it clears it), and the next apply renders it: the Service
  `argocd/argocd-server` as a MetalLB `LoadBalancer` with that address and those source ranges, served over HTTPS
  with ArgoCD's self-signed certificate. Stage 9 writes `status.argocdUrl` (`https://<address>`) and
  `status.argocdSources` once the Service holds the address, and clears both when the block is gone;
  `argocdSources` without `argocdUrl` means a run rendered the block and MetalLB did not give the address
  (`argocd_address_unavailable`). No route returns an ArgoCD credential
  ([managed-services.md](managed-services.md#an-address-for-the-platform-clusters-argocd)).
  An installation is answered with `schedulerNote` while the job scheduler is off: the text of the Check row
  `scheduler`. A spec that breaks a rule, or overlaps the provider's
  `cidrPool`, `sandboxCidrs` or public networks, or puts the MetalLB range in
  `blockedCidrs`, is a `400 invalid_installation`; so is a `storage.import`
  equal to `storage.boot` (the portal token's role on the import store would
  reach the platform's disks), also when the empty `import` took that store
  from the provider. `layout: separate`, `provisionedBy: installer`
  and `seed.mode: existing` are refused until a later release. `controlPlane` is `{node, replicas, cores, memoryMiB,
  diskGiB}`: `replicas` is 1 or 3 (a spec without it means 1, and the answer names it), all machines on `node`; 3
  need a BOM whose cluster chart is 0.1.14 or newer (the preflight's `spec` row). `controlPlane.nodes` (one machine on each
  of several nodes, from v0.20.0) needs three distinct
  lower-case node names starting with `node`, three replicas, a bridge and a BOM with cluster chart 0.3.5 and provider build
  `v0.9.2-pc.6` or newer, and is fixed once an apply has recorded the cluster; see
  [control plane placement](managed-services.md#presets-and-the-control-plane-count). `spec.sandbox` (`{placement: shared|separate|off, nodes, count, cores, memoryMiB, diskGiB, nodeRange, dns,
  proxyAddress, domain, tls: {mode}, system}`: [managed-services.md](managed-services.md#presets-and-the-control-plane-count))
  is taken from v0.12.0 on and refused while the installation's BOM names no sandbox chart: a platform that an
  earlier release installed, until its upgrade (`400 invalid_installation`, "has no sandbox chart", with the release
  to upgrade to); `placement: off` and no block are always taken.
  `tls.mode: secret` (an operator's own certificate) is refused at the save (`400 invalid_installation`) until a
  certificate for `*.<domain>` is stored (`PUT …/certificates/sandbox` below), and while the stored one has expired or
  names another domain. On an installed platform a PUT without the block keeps the stored one. `nodeRange` is one aligned IPv4 CIDR inside the
  platform network, apart from every other range, `cidrPool`, the blocked, management and public networks. Once a run
  built sandboxes (`status.sandbox {placement, nodeRange, proxyAddress, count, nodes, systemCount, systemNodes, chartVersion, certificate,
  builtAt}`; the two counts are the maximum of a group that autoscales), `placement` changes only to `off` and `nodeRange` and `proxyAddress` not at all (`409 fixed_fields`).
  `placement: off` (or an emptied placement) on a platform with built sandboxes is refused while the sandbox provider
  a run registered (`status.providers.sandbox`) is not DISABLED: `409 sandbox_provider_live`, problems
  `["spec.sandbox.placement"]`.
  `spec.sandbox.templates.builds.enabled` admits RUN builds; `spec.sandbox.templates.imports.enabled` admits digest imports. Both default to false, preserve omitted settings independently and require shared placement and a paired registry. Apply records the worker and address in `status.sandbox.imports`; `buildsReady` and `ready` report RUN and import readiness respectively. An explicit false stops new work without removing existing pull access.
  `spec.sandbox.functions` (`{enabled, portalURL, portalCA}`: [managed-services.md](managed-services.md#functions-on-the-sandbox-machines))
  asks a run for the function side of the sandboxes. `enabled: true` is refused while the installation's BOM pins a
  sandbox chart older than 0.2.0 (`400 invalid_installation`, "pins sandbox chart 0.1.0, which has no functions"):
  under every BOM before 0.13.0-rc.1, whose own pins 0.2.1 (0.13.0's pins 0.2.2); a platform is moved there by an
  upgrade, which builds nothing of functions. `portalURL` is the portal's API as sandbox-proxy reaches it, `https`
  only; left empty, the save stores the API's own base URL (`PROXCLOUD_SELF_API_BASE_URL`), and with neither the block is
  refused. `enabled: true` with `placement: separate` is refused (`400 invalid_installation`): this release offers
  functions with placement `shared` only. `portalCA` is PEM certificates only, at most 64 KiB. `enabled: true` is also
  refused while the certificate the portal serves at `portalURL` does not verify for the URL's host with the system's
  roots and `portalCA` (the save opens one TLS connection there; the Check's row `functions-portal` says the same);
  a portal that does not answer the API is not refused for it. A PUT whose `spec.sandbox` names no
  `functions` keeps the stored block. Optional `spec.sandbox.functions.publicEdge` is `{domain,address}`:
  a dedicated zone without `*.` and a free MetalLB IPv4 VIP. It requires enabled functions, shared
  placement, two system machines and a BOM with the public proxy (sandbox chart 0.3.4 or newer).
  Save before uploading the wildcard. Check tests public DNS, which may point at a NAT address.
  Apply publishes `status.sandbox.functions.publicEdge` and provider `config.sandbox.functions.publicEdge`
  after readiness, without enabling public access. To remove it, supply `functions` without `publicEdge`.
  Changes and removal require public access off and no remaining bindings (`409 public_edge_in_use`).
  A zone that covers the custom domain of a function at any location is refused: by the save (`400 invalid_installation`),
  by the Check's row `functions-public`, and by the run before it publishes the edge.
  `spec.sandbox.functions.builds` (`{enabled, acknowledgeSharedNode, registryMirrors, buildpacks}`)
  asks a run to qualify the site for builds of functions from GitHub ([function-build-qualification.md](function-build-qualification.md)).
  `enabled: true` also needs `acknowledgeSharedNode: true`: a build runs on a machine of the platform cluster, with gVisor as the
  one wall between a customer's Dockerfile and that machine. It needs functions on, placement `shared`, the project registry
  (`spec.registry`) and an installed BOM with sandbox chart 0.3.1 or newer and the pinned fetch helper; else the save is refused
  (`400 invalid_installation`). `registryMirrors` are at most four DNS names that builds pull public base images through:
  left out, `mirror.gcr.io`; `[]`, none. A `functions` without `builds` keeps the stored one; `builds.enabled: false` stops new builds.
  In a supplied `builds` block, `buildpacks` is an optional boolean, off by default. Set it to `true` only with builds enabled
  and both `images.buildpacksBuilder` and `images.buildpacksRun` pinned in the installed BOM. A build uses those pins only if
  the site's isolation probe used the same BOM and its exact `images.functionFetch`. Set `buildpacks: false` to withdraw
  consent for that method immediately. After either change, run Apply to qualify the site again before any new build starts,
  including a Dockerfile build.
  Once a run built functions (`status.sandbox.functions {portalURL, portalCA,
  tokenVersion}`, `portalCA` as its sha256; the token itself is in no answer), `enabled: false` with sandboxes
  that stay is refused while the
  sandbox provider's own functions block (`config.sandbox.functions.enabled`) is on: `409 functions_block_on`; and
  while the sandbox provider holds a function record, or while this build has no read of those records:
  `409 functions_exist`; problems `["spec.sandbox.functions.enabled"]` for both. A provider that already holds a `config.sandbox` of another owner (the installer's
  sandbox cluster, or another installation) or another `sandboxCidrs` entry refuses the save (`400
  invalid_installation`). A run registers the sandbox provider in stage `register`, DISABLED, records its id in
  `status.providers.sandbox` and the attach choice applied to it in `status.sandboxAttach`; it writes on the
  installation's Proxmox provider `config.network.sandboxCidrs` (`[nodeRange]`), `config.sandbox` (`pool`, `nodes`,
  `dns`, `unsecuredMinAgeMinutes`, and for the platform network `platformInstallationId`, `mode`, `bridge`, `vlan`,
  `deny`; `maxMachines` while the sandbox group autoscales; `shared`: `peers`, `kubeletSources`; `separate`:
  `loadBalancers`, `proxy`) and `secret.sandboxKubeconfig`,
  and takes them away when sandboxes are switched off or the platform is removed
  ([managed-services.md](managed-services.md#the-sandbox-provider)). A run of a platform with a group that autoscales also
  writes `config.reservedPlatformMemory` there (Proxmox node → MiB, what the groups may add above their minimum): the
  portal keeps that memory free when it places servers, clusters and failover copies. A sandbox provider with
  `config.platformInstallationId` is refused a status other than DISABLED while the job scheduler is off (`409`), on
  top of its release gates; `config.sandbox.mode: shared` on a sandbox provider tells the portal that its identity
  holds namespaced rights only where it bound them.
- `spec.databases {engines[], offer[]}` names the database engines beyond PostgreSQL the platform runs an operator for, today
  `mariadb`, and with `offer` (from v0.18.0) those of them that customers may create a database of. An unknown engine, `postgresql`
  or one listed twice is `400 invalid_installation`, and so is an engine the installed release's BOM has no operator for, one in
  `offer` that is not in `engines`, and one in `offer` while that BOM pins a database chart before 0.7.0 (the message names the
  release to upgrade to). A PUT of an installed platform without the block keeps the stored one. A block is taken as it is sent: without
  `offer` nothing but PostgreSQL is on sale after the next apply, and `{}` empties it. `status.databaseEngines` lists the engines a
  run took on; a save that drops one of them from `engines` is `409 fixed_fields`. A change of `offer` hurts no database
  ([managed-services.md](managed-services.md#database-engines-beyond-postgresql)).
- `spec.registry {enabled, host, address, sizeGiB, defaultQuotaGiB, mirrors, imageReportClaim, portalURL, portalCA, tls {mode, acmeEmail, issuerRef}}` asks for the
  platform's container registry ([managed-services.md](managed-services.md#container-registry)). It is `400
  invalid_installation` while the installed release's BOM has no registry: every release before 0.18.0. `tls.mode` is
  `acme-dns-cloudflare` (also when absent), `upload` or `issuer` (registry chart 0.2.0 or newer). For `issuer`, set
  `tls.issuerRef` as below. An Issuer must be in `registry` and cannot be named `registry-acme`. Use a publicly trusted
  certificate. An empty `portalURL` is filled in with `PROXCLOUD_SELF_API_BASE_URL`.
  Optional `mirrors {enabled, docker, github, quay, kubernetes, anyPublic, anonymous, max}` (registry chart 0.3.0 or
  newer) turns on [pull-through mirrors](managed-services.md#container-registry) for the projects: `max` is how many
  mirrors one project may have, from 1 to 20, 5 without the field; `kubernetes` also needs `anonymous: true`, because
  `registry.k8s.io` takes no login; the worker needs outbound HTTPS on port 443.
  Optional `imageReportClaim` (registry chart 0.3.0 or newer) names an existing claim in namespace `registry` for
  read-only report exports. Use one DNS label other than `registry-data`. Set it after the first apply creates the namespace.
  A PUT of an installed platform without the block keeps the stored one. `status.registry {host, address, sizeGiB, storage,
  diskMBps, diskIOPS, tlsMode, tlsIssuerRef, defaultQuotaGiB, imageReportClaim, portalURL, portalCA, applied, sandboxes}` is what a run built or began to
  (`portalCA` as its sha256; `sandboxes`: the firewall of every sandbox machine opens it; `defaultQuotaGiB`: what its provider
  was given, 0 before it is registered). While it is there a save that switches the registry off is `409 fixed_fields`. So is
  another `sizeGiB` once the volume is recorded, and another `host` or `address` once the provider is registered. A `host`
  that the registry provider of another installation has is `400 invalid_installation`, also when that provider is disabled. `status.registryAttach` is the attach choice applied to its provider.
- `spec.objectStore` is reserved for the paired tenant and internal stores. `adminSources` lists the IPv4 CIDRs
  that may reach the gateway admin ports 9443/9444 (default `spec.seed.apiSources`). Use one to 16 CIDRs with
  prefixes from `/8` through `/32` that do not overlap the tenant pool, a sandbox or a public network.
  Omitting `mode` is the same as `standalone`. Before the pair is built, `mode: "distributed"` opts in to four
  RustFS members per store and requires `storageNodes` with exactly four distinct Proxmox host names on the
  platform bridge. With this mode, `tenantSizeGiB` and `internalCapacityGiB` are per drive. Changing topology
  after a run began building the pair returns `409 object_store_preserved`. Automated switch-off of a
  distributed pair with a recorded operation is refused even with delete-data approval. A Remove with that approval
  is accepted only while `status.storeBootstrapDone` is false, and its run fails with `object_store_preserved` if a
  volume exists in either store namespace or the platform cluster cannot show that. See
  [Distributed RustFS on four hosts](managed-object-storage.md#distributed-rustfs-on-four-hosts).
  `caCert` is an optional PEM bundle for a gateway certificate that is not from a public CA.
  When you enable the stores, set `spec.objectStore.host` to `s3.<site domain>` and
  `pathStyle` to `true`; the API rejects invalid new or changed values with `400 invalid_installation`.
  The host that runs the API must resolve `host` to `gatewayIP` and
  reach it on TCP 443, 9443 and 9444 from an address in `adminSources`; without it stage 10 stays waiting with
  `component_unhealthy` and `object-store-admin` stays a warning
  ([managed-object-storage.md](managed-object-storage.md#network-and-dns)).
  `tlsSecretRef` is optional: empty uses the fixed gateway Secret name `s3-gateway-tls`; when set it must be a
  separate Secret name (never a store's `-root` Secret). `tls` picks the gateway's certificate source (with
  `pagesWithoutCookies` the only field a save may change once a run built the stores; any other diff is then `409
  object_store_preserved`):
  - `{"mode": "internal"}` (default; absent or empty `mode` means internal): the chart mints a self-signed CA and a
    serving certificate for `s3.<site>`; `acmeEmail` must be absent.
  - `{"mode": "upload"}`: the operator's stored certificate for use `s3-gateway` (`PUT …/certificates/s3-gateway`),
    which must name the exact host `s3.<site>` (or a wildcard `*.<site>` that covers it); a save or preflight is
    refused while none is stored or it cannot serve the host.
  - `{"mode": "acme-dns-cloudflare", "acmeEmail": "ops@example.org"}`: Let's Encrypt by DNS-01 with the Cloudflare
    API token stored through `PUT …/store-acme-token`; the save and preflight refuse it while no token is stored or
    the email is not valid.
  - `{"mode": "issuer", "issuerRef": {"kind": "ClusterIssuer", "name": "site"}}` (gateway chart 0.5.0 or newer):
    reference an existing cert-manager `ClusterIssuer` or an `Issuer` in the gateway namespace. Both fields are
    required. `name` is a DNS subdomain of at most 253 characters. The chart reserves Issuers `s3-acme`, `s3-ca-issuer`
    and `s3-selfsigned`. No upload, token or `acmeEmail` is needed. Both services reject `issuerRef` in other modes
    and reject `issuer` on an older chart (`400 invalid_installation`). A running gateway also rejects a direct
    switch between `internal` and `issuer` with this error. The applied reference is `tlsIssuerRef` in
    `status.objectStore` or `status.registry`. Wait until all API replicas and workers support this mode before using it.
  - `acme-http` is refused (`400 invalid_installation`): the gateway address is inside the site's private load
    balancer pool, the chart has no port 80 listener and a LAN site has no public route. Other modes and an email
    outside `acme-dns-cloudflare` are refused.

  `pagesWithoutCookies` (boolean, absent is `false`) makes a web page that is opened from a bucket run without cookies
  and local storage ([managed-object-storage.md](managed-object-storage.md#pages-from-buckets)). `true` is `400
  invalid_installation` while the platform's BOM names a gateway chart before 0.4.0 or none. A block without the field switches it
  off, so send the block as you read it. `gatewayIP` must not be the
  address of `access.argocd` or `sandbox.proxyAddress` (`400 invalid_installation`, whichever of them the save changes),
  nor, when it is new, one a run last gave to either. While no run built a store, the
  saved block is free: leaving it out of a PUT or sending `null` takes it back, `{"enabled": false}` switches it off
  without `deleteData`, and it can be changed and enabled again. Once anything shows that a run built one, or may have,
  the answer of `GET /installations/{id}` lists it in `objectStoreHeldBy` (strings; absent otherwise): the claim journal,
  a store component or volume in the status, `status.storeBootstrapDone`, `status.objectStore`, the object storage
  provider of an installed platform, or the root credentials a run seals in stage `workload-platform`. The provider kept
  after Remove is not evidence of a store, even if the next apply fails before reaching that stage. From then on a PUT without the block,
  one that enables or disables it and any diff but `tls` and `pagesWithoutCookies` is refused with `409 object_store_preserved`, whose message
  names what holds the block; it is never a `200` that keeps the block. Send the block as you read it. A disabled block
  keeps the stored settings while disabled; if none exist only `enabled: false` is saved. A TLS reference is a Secret name, not its contents. Never send keys here.
  If the pair is not enabled and either store has a recorded component or volume or the claim journal is present, or
  the journal of an enabled pair names no operation of this installation, preflight fails, the plan is blocked and an apply returns
  `409 object_store_preserved` before enqueue. An apply finishes the journal that an interrupted run left
  ([managed-object-storage.md](managed-object-storage.md#upgrade)). A Remove returns it whenever anything is recorded of a store (the claim
  journal, a component, a volume, `status.storeBootstrapDone` or `status.objectStore`), an enabled and completed pair
  included, even with the typed Remove confirmation (`confirm: "remove <name>"`). Both go on when the request carries
  the delete-data approval: `deleteData: "delete the data"` (any other value is `400 invalid_delete_data`). On a
  PUT `deleteData` lets an enabled store block be turned off to a bare `{"enabled": false}` block and nothing
  else; on `POST …/runs` it lets a Remove, or an apply whose settings no longer enable the pair, go past the
  refusal, and that run deletes the recorded store volumes, the store Applications (with ArgoCD's resources
  finalizer) and the store records at stage `cluster` ([managed-services.md](managed-services.md#optional-stateful-components-feature-selection-and-the-delete-data-approval)).
  The approval changes nothing for an apply whose settings keep the pair enabled; a Remove with the
  approval deletes the data. `part: "seed"` does not take it. A
  queued run resumed by this build without the approval stops before provisioning or deleting resources. Use a
  build that supports the full lifecycle; do not clear the stored settings or volume inventory to retry.
- `GET|PUT /installations/{id}`: the PUT replaces `name` and `spec`, names
  the `rev` it read (`409 rev_conflict` otherwise), may carry `registryPrice` (a body of `POST /price-plan/rule` with
  `resourceType: registry`, on a PUT whose settings have the container registry on; it needs `admin:price_plan:manage`, and
  both are stored in one transaction: a refused save writes neither. It is one hourly price of `size_gb` with one tier that
  has only a `value` of 0 or more, without filters and modifiers: `400` for any other, for another type, for a registry that
  is off and on the POST of a new installation. `404` for an unknown plan, `409` when the plan does not bill the registry
  (disabled, not public, or for other providers) or when any enabled public plan that does has a rule for `registry` already),
  and may carry `deleteData: "delete the data"`
  (`400 invalid_delete_data` for any other value) to turn the block of a built store off. A PUT without
  `spec.objectStore` takes a block no run built back, and is `409 object_store_preserved` for any other. It is refused during a run
  (`409 run_active`) and for a fixed field (`409 fixed_fields`): `serviceId`
  always; once a run succeeded also `provisionedBy` (but a stored `installer`
  may become `portal`), `layout`, `name`,
  `spec.network`, the seed's mode, pool, node and address, and the cluster's
  name, endpoint, `controlPlane.node` and node groups (their names: a group's `nodes`, count and size can change).
  Once a run succeeded a `preset` other than `custom` is the same `409 fixed_fields` (`problems`: `preset`), with
  every spec, and nothing is stored: a preset fills a draft. On such a platform a spec that leaves out
  `clusters`, a cluster's `controlPlane` or its `nodeGroups` keeps the stored ones (missing means keep, never
  a default); a `controlPlane` or a group that is sent is taken as sent and checked whole.
  A control plane count below the one a run built (`status.clusters[].controlPlaneReplicas`,
  written by stage 7 before it hands a count above one to the cluster; absent means one) is the same
  `409 fixed_fields`, with the reason as its message: 3 to 1. From 1 to 3 is saved, and a 3 no run built goes back to
  1. A count above one on an installation whose BOM names a cluster chart older than 0.1.14 is a
  `400 invalid_installation`; `controlPlane.nodes` equal to `[node]` is accepted and not stored. A draft can be corrected; no route deletes
  one. The answer of a POST or PUT may carry `siteChanges`: what the save wrote
  into the provider's `config.network`, so that nobody has to. `blockedCidrs`
  are the CIDRs added to the provider's `blockedCidrs` (the seed's address, the
  API address and the node range, as far as no entry covered them; never the
  MetalLB range). They are recorded in `config.network.platformBlockedCidrs`,
  and `blockedCidrsRemoved` are the recorded entries a later save took off
  because the settings no longer need them; an entry the operator wrote is
  never removed, and a Remove takes nothing off. `zoneWithoutDhcp` names the default
  tenant zone whose config now says `"dhcp": false`: a `simple` zone whose
  config said nothing about DHCP and that Proxmox does not have yet (a zone
  that exists is never changed). `problem` says what could not be done. The
  audit event of the save carries both under `providerNetwork`.
- `POST /installations/{id}/vault/prepare` and `POST /installations/{id}/vault/prepare-claim`
  check live system placement, the `std` storage class and local disk space before writing either intent.
  At `namespace_prepared` only, `PUT /installations/{id}` can restore the saved system hosts
  to match the live MachineDeployments without replacing the namespace or seal. Use the new
  revision with the original namespace receipt for [Raft claim preparation](managed-vault-raft-claim.md).
- `PUT /installations/{id}/credentials`: `{capi: {tokenId, secret}, csi:
  {tokenId, secret}}`, either or both, write-only. The ids must be
  `capmox@pve!capi` and `csi@pve!csi` (the managed-services script's), the
  secrets UUIDs. They are sealed with the data key in `platformSecret`; without
  `PROXCLOUD_ENCRYPTION_DEFAULT_KEY` the route answers `409 no_encryption_key`.
  No route returns a secret: an installation shows `credentials.{capi,csi}.tokenId`.
  The other body is `{enroll: "PC-ENROLL:…"}`, alone: the line the root command
  printed, base64 of `1:<installation id>:<unix time>:<capi secret>:<csi secret>`
  (a token the command kept has an empty field). A line that is not one, or of
  another installation, is a `400 invalid_enrollment`; a line whose time is more
  than five minutes ahead of the portal's clock is a `400
  enrollment_clock_ahead`; a line stored before, or
  printed no later than the one stored last, is a `409 enrollment_replayed` and
  changes nothing. No answer quotes the line.
- `PUT /installations/{id}/certificates/sandbox`: `{certificate, privateKey}`, PEM text: the server's certificate
  for `*.<spec.sandbox.domain>` first, then its intermediates, and its key without a passphrase. Checked as a load
  balancer certificate is (size, chain order and signatures, an RSA 2048 to 8192 or ECDSA P-256 or P-384 key that
  belongs to the first certificate), and refused too when it has expired or is not valid yet, when the first
  certificate is a certificate authority's, or when it does not name the hosts under the domain: `400
  invalid_certificate` with the reason, and the stored certificate stays. The installation must have saved sandbox
  settings with a placement and a domain (`409 no_sandbox_domain`). Taken, it replaces the stored one, sealed with the
  data key (`409 no_encryption_key` when `PROXCLOUD_ENCRYPTION_DEFAULT_KEY` is missing or shorter than 32
  characters); the answer is the installation, whose `certificates.sandbox` says what it holds (`subject`, `issuer`,
  `dnsNames`, `notBefore`, `notAfter`, `fingerprint`, `keyType`, `chainLength`). No route returns the key; the audit
  entry holds the fingerprints. For every use, `409 certificate_domain_changed` means the saved domain or host changed
  while the upload was checked: nothing is stored. With `tls.mode: secret` the next apply writes it into
  sandbox-proxy's Secret. The other uses are `functions-public`, `s3-gateway`, `registry` and `vault` below; any other use is a `404`.
- `PUT /installations/{id}/certificates/functions-public`: same write-only body. The trusted leaf must include
  `*.<spec.sandbox.functions.publicEdge.domain>` as a SAN (`409 no_public_domain` without saved settings,
  `400 invalid_certificate` for an invalid chain, key, date or wildcard). The response includes only certificate
  metadata in `certificates.functions-public`. Apply to install or renew it independently of private TLS.
- `PUT /installations/{id}/certificates/s3-gateway`: the same body and checks, for the services gateway's host: the
  first certificate must name exactly `spec.objectStore.host` (`400 invalid_certificate` otherwise), and the
  installation must have an object store block with a host (`409 no_store_host`). With `spec.objectStore.tls.mode:
  upload` the next apply writes it into the gateway's TLS Secret; the answer's `certificates.s3-gateway` says what it
  holds. No route returns the key.
- `PUT /installations/{id}/certificates/registry`: the same for the container registry: the first certificate names exactly
  `spec.registry.host` (`409 no_registry_host` without a valid one; a block saved with `enabled: false` has one too, and
  that is the way to a first certificate: the save that enables `tls.mode: upload` needs it stored), and it has to be publicly trusted, with its intermediates:
  one of a private CA is `400 invalid_certificate`. With `spec.registry.tls.mode: upload` the next apply writes it.
- `PUT /installations/{id}/certificates/vault`: the same public trust and key checks for `spec.vault.host`
  (`409 no_vault_host` without a valid saved DNS name). The installation reports `certificates.vault`, never the key.
  With `spec.vault.tls.mode: upload`, send this PUT after namespace preparation and before claim preparation to stage
  the public TLS source. A draft stores the upload only. For both Vault credential PUTs, `409 vault_tls` means the
  portal could not safely stage the source; inspect the namespace and Secret before retrying. After an interrupted
  write, a new credential can replace the previous one without resending its value. The public
  edge serves it after [enrollment](#managed-vault-edge-enrollment) from `bao-<installation ID>-public-tls`; a renewal
  needs a new bundle name. See [Managed Vault public TLS](managed-vault-public-tls.md).
- `PUT /installations/{id}/store-acme-token`: `{provider: "cloudflare", token, use?}`, write-only: the Cloudflare API token
  the `acme-dns-cloudflare` mode's DNS-01 solver uses, sealed with the data key and never returned (the installation
  answers `storeAcme.stored`); `400 invalid_token` for a missing or too short token, `404` for another provider or use,
  `409 no_encryption_key` as above. `use` is `s3-gateway` (also when absent), `vault` (below) or `registry`: a token of the container
  registry's own (`registryAcme.stored`), for a name in a zone the gateway's token does not reach. Without one the registry
  uses the gateway's. `use: vault` stores a separate token (`vaultAcme.stored`) and never borrows a gateway or
  registry token. With `spec.vault.tls.mode: acme-dns-cloudflare` and a contact `acmeEmail`, send this PUT after
  namespace preparation and before claim preparation. The PUT also reserves the certificate resources through
  Kubernetes admission. The chart requests a certificate after bootstrap.
- `GET /installations/{id}/object-store-ca`: `{ca, sum}`, the public certificate of the gateway's internal CA
  (`status.objectStore.tlsCa`) and its sha256, for the clients of `https://s3.<site>` to trust in `internal` mode;
  `404` until a run recorded it.
- `POST /installations/{id}/preflight`: read-only, not audited; `{ok, checks}`
  with rows `flags`, `scheduler` (a `warn` that says what tenants miss and the command that turns the job scheduler
  on; `ok` while it runs), `spec`, `network`, `bridge`, `isolation`, `sandbox-dns` (when sandboxes are enabled and the node networks are known: `fail` if isolation blocks every resolver in `spec.sandbox.dns` or its default `spec.network.dns`, `warn` if only some are blocked or the installed platform has already registered this sandbox deployment), `tenant-network`, `tenant-path`, `csi-vmid`, `sandbox` (present while `spec.sandbox` asks for sandboxes: whether the portal token can make pool `proxcloud-sbx` and open it for the sandbox machines, and whether the pool is free; a warning when the ACL row of a built shared group is gone), `functions-portal` (present while `spec.sandbox.functions` is enabled: `fail` while the certificate the portal serves at `portalURL` does not verify for the URL's host with the system's roots and `portalCA`, as sandbox-proxy would verify it, as on a compose portal in TLS mode `internal` that still serves Traefik's default certificate; `warn` when the API got no certificate from there; the route opens that one TLS connection), `credentials`, `machines`, `control-plane-memory`, `control-plane-cpu`, `kamaji-cpu`, `nodes`, `certificates`, `capacity`,
  `privileges:capi`, `privileges:csi`, `privileges:kubemint`, `mint-scope`, `pool-fence`,
  `token-scope`, `iso-store-visibility`, `boot-iso-grant`, `boot-iso`, `placement`, `boot-store`,
  `pve-api-rule`, `seed-backup`, `argocd-access`, `images`, `vault` (present while a Vault is recorded, never a `fail`: the phase of [its status](managed-vault.md#vault-status) and what it needs, `ok` when it is ready or published), `database-price` (from v0.18.0, present while `spec.databases.offer` names an engine: a `warn` when no price
  rule matches a version of it that customers can create, or that was not checked), `database-versions` (from v0.18.0, in its place, a `warn`,
  when the databases provider lists only versions of the engine that are out of support, so nobody can create one), `vault-site` (present while the release's BOM has Vault or the settings do, never a `fail`: names
  the missing SSO guard, a platform release without Vault, and an object store that is off or distributed; `warn` only when the settings have Vault), `block-volumes` (always there, `ok` or `warn`: whether tenant
  clusters get block volumes, with the text of `GET /api/v1/admin/service/{id}/block-volumes`), and while `spec.objectStore` is enabled with the platform
  cluster readable: `object-store-copy` (always a `warn`: no copy outside the host), `object-store-address` (`fail`
  when a LoadBalancer Service other than the store gateway's own has `gatewayIP` or asks for it, `warn` when the
  Services cannot be read or the next apply takes the address away there), `object-store-claims` (until a run sent the
  stores' claims, so absent once `status.storeClaims` exists: `fail` with the names when a claim or volume is in a store
  namespace, a volume was released by one, or a `std` volume has no owner, by the rule the apply refuses by, and when
  the `std` StorageClass does not match the boot storage. Volumes that cannot be read, also because the platform cluster
  could not be opened, are `fail` on an installed platform, and `warn` before the first install finished), `object-store-ready` (both RustFS
  stores have a Ready pod), `object-store-admin-sources` (`fail` when an admin source CIDR overlaps the tenant pool,
  a sandbox or a public network), `object-store-admin` (the internal store's root Secret is present and the run
  recorded that the portal reached the internal store's admin frontend with the root credential
  (`client.CheckRustFS`, `status.storeBootstrapDone`); `warn` before it), `object-store-space` (the pair fits each system
  node's boot store with headroom; `fail` when not; omitted once the run recorded store inventory),
  `object-store-tls` (the certificate source and its state: `internal` reads the gateway `Certificate s3-gateway`
  and the CA secret `s3-ca` and prints the CA sha256 short sum; `upload` reads the stored `s3-gateway` certificate
  and warns within 30 days of expiry or once expired; `issuer` checks the reference, readiness and expiry of
  `s3-gateway`; `acme-dns-cloudflare` prints the certificate's state; a read
  failure warns, never fails), and in `acme-dns-cloudflare` mode `object-store-tls-acme` (`warn` with the
  Certificate's Ready reason and message verbatim, pointing at `kubectl describe challenge` when empty). While
  `spec.registry` is enabled: `registry-copy`, `registry-namespace`, `registry-address`, `registry-dns`,
  `registry-space`, `registry-tls`, `registry-ready`, `registry-volume`, with `imageReportClaim` `registry-reports` and,
  with `mirrors.enabled`, `registry-mirror-egress`
  ([managed-services.md](managed-services.md#container-registry)); only the namespace, the address and the space can be
  `fail`, and only before the registry is built. `vault-tls` checks the managed certificate source before enrollment
  and the live Vault listener afterwards. It warns if verification fails or the certificate expires within 30 days.
  `argocd-access` is present while the spec has
  `access.argocd`: `fail` on an address or sources the spec check refuses, `warn` when a source range contains the
  address of a Proxmox node (where tenant traffic leaves under that address, tenants then reach the ArgoCD login
  page), the nodes' networks could not be read or a stored source has host bits (a save refuses a new one: Kubernetes
  1.36 does), `ok` otherwise. `seed-backup` is present once the installation has a seed VM and never
  fails: `ok` with the archive's time and store when the portal sees a `vzdump` archive of the seed VM younger than
  24 hours. Proxmox lists a VM's backups only to a token with `VM.Backup` on that VM or `Datastore.Allocate` on the
  store (a `200` without them otherwise), and the portal token is fenced off the seed VM, so the portal sees them on the
  provider's import store (portal token) and on the platform's ISO store (`capmox@pve!capi`) alone. For any other
  backup store of the seed's node the message says that the portal cannot see backups of the seed VM there and what
  to check in Proxmox; the row is then `ok`, and `warn` while an upgrade that replaces the seed's k3s waits to be
  started. `warn` also when every backup store was read and none holds an archive younger than 24 hours. `boot-store` fails when Proxmox has no storage of
  the boot store's name or it takes no disk images, and warns when the store also
  holds disks of VMs that are not the platform's (listed with the CSI token, once both tokens are stored; of the
  pool `pc-templates` only the templates are left out, a VM of that pool that is no template is listed).
  `pve-api-rule` never fails: `ok` before the first install and when the cluster
  firewall holds the installation's rule (comment `proxcloud:pve-api:<id>`), `warn`
  when an installed platform's rule is missing. It reads the rule, not the traffic: the rule's sources are the
  platform machines' addresses as the node sees them, and the message says that a site whose router translates
  them needs a rule for the translated address. A row's `status` is `ok`, `fail` or `warn`; `ok` in the answer is
  false only when a row failed. `csi-vmid` never fails: it warns when a guest has VM id 9999
  (see the connection test's row of that id). `tenant-network` never fails. It reads the provider's default
  zone in Proxmox: `warn` when that zone has DHCP, when it does not exist yet and is
  configured as a `simple` zone without `"dhcp": false` (ProxCloud then creates it with DHCP), or when the zones
  could not be read; a tenant Kubernetes cluster create on a network of such a zone is
  refused with a `400`, except on a Kubernetes provider with shared workers
  (`cluster.shared`), which uses no tenant network. It is `ok` for a zone without
  DHCP, and absent when the provider names no zone.
  `capacity` counts the sandbox machines of `spec.sandbox` too, and fails, also on an installed platform, for sandbox
  machines no run has built on a node without the room (as for a control plane that grows).
  `capacity` is absent while the CAPI token is not stored. It fails before the first install when a node's memory,
  less the configured memory of the other VMs and containers on it as the CAPI token lists them, is smaller than what
  the settings place there with one spare machine for the control plane. It is `warn` when that fits and one spare
  machine per group and node on top does not, on an installed platform, and when the nodes could not be read.
  On an installed platform it fails in one case: the settings ask for more control plane machines than a run built
  (`status.clusters[].controlPlaneReplicas`, absent means one) and their node has no room for them. The message
  names the node, the memory the settings place there, what can be reserved, and both counts.
  `control-plane-memory` is a `warn` and is present only while the settings give a control plane machine less than 6144 MiB.
  `control-plane-cpu` reports the platform cluster's own control plane, not hosted clusters. It is `warn` if a running
  machine averaged over 80% CPU in the last hour or Proxmox could not be read, `ok` otherwise. It uses the same VM
  history and 30-minute minimum as `kamaji-cpu` below. Neither CPU warning blocks a run.
  `kamaji-cpu` never fails: `warn` when a running machine of the group `kamaji` used more than half of its cores in the last hour, by
  the record Proxmox keeps of the VM (`rrddata`, with `capmox@pve!capi`), and when that cannot be read; `ok` with the numbers otherwise.
  It is absent until such a machine has 30 minutes of that hour on record.
  `bridge` fails when a node the settings use has no bridge or vnet of that name, or (mode `routed`) when a vnet of
  that name exists and is not the installation's; on an installed platform the same finding is `warn`.
  `tenant-path` never fails either and is absent in the same case. It reads the layout (the default zone's kind,
  the nodes it translates tenant traffic on, the nodes of the platform machines, and whether such a node holds the
  platform gateway on the platform bridge) and is `warn` when a node that translates also hosts a platform machine
  without routing the platform network, or when Proxmox could not be read; `ok` for mode `routed`. Where the platform
  bridge is a vnet of a VLAN zone it names the node leg command (and, for a node with a connected address there and a
  direct route for tenant traffic, the one SNAT rule), and says so when a node has a leg that was added by hand, which
  the next network reload removes. It cannot see whether either is in place, so it stays `warn`. It opens no
  connection, so `ok` does not prove that tenants reach the platform; `…/tenant-path-probe` below does, and for a VLAN default
  zone, where that probe is refused, the row names the check from a tenant's server ([managed-services.md](managed-services.md#the-path-from-tenants-to-the-platform)).
  `nodes` never fails: `ok` when every node of the platform cluster is Ready, `warn` with one line per node that
  is not, and for a Node that no Machine owns (Cluster API removed its machine and left the Node object) the line
  says that the next apply deletes it. Absent while the seed or the platform cluster cannot be read.
  `certificates` never fails either and is absent in the same case: `ok` when the Deployments `cert-manager`,
  `cert-manager-cainjector` and `cert-manager-webhook` in namespace `cert-manager` are available on the seed and on
  the platform cluster and every `certificates.cert-manager.io` there has condition `Ready=True`; `warn` with one line
  per Deployment or Certificate that is not (the Certificate's reason and message). It is the view before and after an
  upgrade that moves cert-manager: no run waits on it, so a Certificate that was not Ready before the upgrade does not
  hold it, and a Certificate that is not Ready keeps the certificate its Secret holds until a new one is issued.
  `machines` never fails either, and is absent while the installation has no VM. It reads, with the CAPI
  token, the VMs of the pools `proxcloud-seed` and `proxcloud-system` that carry the installation's tag:
  `warn` with one line per VM that is stopped (start it in Proxmox, `qm start <vmid>`) or that has no
  `onboot` (the next apply sets it, or `qm set <vmid> --onboot 1`) or that the token could not read (the
  other VMs are still listed), or when the pools could not be read.
  `isolation` is a warning, never a failure, when the rules in place differ from the provider's settings only in
  what names the installation's own sandbox range: a run writes those itself where it adds or removes the range.
  `isolation` fails, naming the CIDRs missing from `blockedCidrs` (a save of
  the installation adds them), when
  the seed, the API VIP or the node range is outside the blocked and management
  networks, and when the cluster firewall's isolation rules are not the ones the
  sync writes (a provider sync writes them without a project only for a provider
  that has an installation, in any phase, so `POST /installations` comes before
  the sync and the sync before this check; it writes none for
  a `cidrPool` over a management network, for rules in place for another pool
  for rules in place that drop something the provider's set does not or accept
  other sandbox endpoints, and for rules that are not the provider's set while
  a project's rules for the pool are in place, which the message names; and
  none for a provider with status `DISABLED`, which the message says); with no
  tenant network on the whole Proxmox cluster yet it passes. `mint-scope` fails
  when the portal token holds `User.Modify` or `Permissions.Modify` on `/`,
  `/access` or `/access/groups`, where it could create an API token for any user
  (`root@pam` included), or `Permissions.Modify` on `/pool`, and says to run the
  identities script again; and when `capmox@pve` or `csi@pve` is not in the group
  `proxcloud-kube`, with the `pveum user modify` line that puts it there. `token-scope` fails
  when `capmox@pve!capi` or `csi@pve!csi` holds a privilege on `/pool`, `/storage`
  or `/vms`, and names the `pveum acl delete` command, or which row of
  `pveum acl list` is the one to remove. A row that cannot be read fails.
- `POST /installations/{id}/tenant-path-probe` `{node?}`: starts the tenant path test and answers `202` with the
  probe in state `running`; `GET` on the same path (`admin:service:read`) answers the installation's last probe
  (`404 no_probe` before the first). The one check that writes to Proxmox, so it is audited like every installation
  write and never part of the preflight: a throwaway network in the provider's default tenant zone (a free /28 from
  the end of `cidrPool`, with SNAT), a throwaway VM `pc-probe-<id>` cloned from an Ubuntu or Debian image
  on `node` (default: the control plane's node; it must host a platform machine) into `pc-templates`, with a fixed
  address in every zone. The image is resolved in the provider's catalog as a tenant's server create resolves one, and
  only one of this portal's own is taken: a template that Template updates imported for this provider (a finished import whose
  template at that node and VM id still has the import's name and source digest), or one that
  `config.templates` names with its VM id; the clone's disk goes to the store of the provider's default storage
  profile on that node. TCP connections
  through the guest agent, then both removed, on every path, with an 8 minute limit. A probe still `running` 12 minutes
  after its start was cut off by an API restart: `GET` answers it as `error` with what it may have left, and a new
  start is taken. Refused with `409` and a code
  before anything is created: `not_installed`, `no_tenant_zone`, `vlan_zone` (the default zone is a VLAN zone: no node translates there),
  `invalid_node`, `probe_running`, `run_active`, `tenant_leg` (network changes are paused, `config.networkChanges`: the
  test applies SDN twice and could cut the path it tests, or activate an edit nobody applied; the message has the reason),
  `no_os_template` (no such image on that node; the message names the published templates that are not this portal's), `no_target` (from the ProxCloud host nothing answers on port 6443 or 5432 of
  the first 32 addresses of the load balancer range; when a 6443 answers, 5432 listeners are not targets). A timeout from the
  test VM can mean that the cluster's Allowed API CIDRs or the database's `allowedCidrs` drop its translated source address.
  The probe: `{id, state, node, image, template, storage, requestedBy,
  startedAt, finishedAt, step, vmid, vnet, source, targets[], message, left[], notes[]}`. `image` is the catalog
  image the VM is cloned from, `template` its template on `node`, `storage` the store the clone's disk goes to
  (absent: the template's own); the `202` answer carries them already. `notes[]` is what Proxmox may keep by itself
  and the cleanup cannot remove: the DHCP mapping of the test VM's NIC in a zone with a DHCP server. `state` is `running`, `passed`
  (every target opened or was refused, and the platform's own API address did not answer), `failed` (a target the
  host opens gave no answer from the tenant network, or the platform's API address answered) or `error` (the test
  could not be done: nothing is known). `targets[]` are `{address, port, expect: open|closed, result:
  open|refused|none}`; `left[]` names what the cleanup could not remove, with the command. One probe tests one node
  ([managed-services.md](managed-services.md#the-path-from-tenants-to-the-platform)). Not verified on a lab.
- `GET /installations/{id}/plan[?target=<sha256>]`: what an apply does
  (`installed`, `target`, `newer`, `changes`, `blocking`, `upgrade`). `upgrade.effects` holds
  `{service, interrupts, what}` for each service customers use: `what` is what they notice of the upgrade, `interrupts`
  says to tell them first. It is absent when the upgrade replaces machines: the rows `roll/...` say it then. With the row `announcers` in
  `upgrade.changes` it has a line for the addresses of clusters and databases. When new clusters start to request CPU it has the line
  `Kubernetes clusters, afterwards`, which asks the operator for a bump of all clusters ([managed-k8s.md](managed-k8s.md#cpu-of-a-hosted-control-plane)). While the row `kamaji-cpu` of the Check warns of busy machines, the line
  `Kubernetes clusters` of an upgrade that restarts something on the platform cluster says so, with `interrupts` true; that blocks nothing. `target` is
  the BOM an apply without `targetBom` runs with: this release's for a new
  installation (`changes` then lists every component), the installed one for an
  installed platform, and the target of an upgrade that has started. On an
  installed platform `changes` is empty unless the saved settings ask for more
  control plane machines than a run built: then it holds
  `{cluster: "pc-platform", name: "controlPlane.replicas", from: "1", to: "3", stage: "cluster", impact}`,
  and when the node has no room for them `blocking` holds the message of the
  Check row `capacity`, with the numbers. The route reads the nodes with the CAPI
  token for that case alone; when they cannot be read nothing is added, and stage
  1 of the apply, which runs the same row, decides (`preflight_failed`). `blocking` also holds `record_outdated: ...`
  when the platform runs newer charts than the record's release has (a restored portal database): an apply without a
  target ends with that code and writes nothing, and `upgrade` is the way out. `unexpected_rollout: ...` blocks an upgrade
  whose settings have fewer machines than serve now, as those of a restored record can
  ([managed-services.md](managed-services.md#when-the-record-is-older-than-the-platform)), or change the size, boot store, node
  image, sandbox DNS or nodes of a node group without an apply that has done it. `capacity_short: ...` in `upgrade.blocking` refuses an
  upgrade that has not started when no `system` machine has room for a pod that it starts beside the running one. `changes`, or `upgrade.changes`
  when only the upgrade does it, holds `{cluster: "pc-platform", name: "etcd.members", from: "1", to: "3", class: "chart",
  stage: "workload-platform", impact, blocking}` while the run would give the tenants' etcd more members; what stands against it
  (no room, a certificate, a volume left over) is in `blocking` beside it as `etcd.members: ...`, which also says, without that row, that a member finds no
  machine with room for its CPU request ([managed-services.md](managed-services.md#three-members-of-etcd)). A row without `to` says that the platform cluster could not be read. `upgrade.changes` holds
  `{cluster: "pc-platform", name: "etcd.cpu", to: "50m", class: "chart", stage: "workload-platform", impact}` when the move replaces the
  members for a CPU request alone, as the one from 0.17.x to 0.18.0 does. It holds `{cluster: "pc-platform", name: "evictAfterSeconds",
  to: "<components>", class: "chart", stage: "workload-platform", impact}` when the move replaces the pods of these components once because
  they leave a lost machine sooner ([managed-services.md](managed-services.md#a-system-machine-that-is-off)). Where a run has begun to install the object stores it holds
  `{cluster: "pc-platform", name: "objectstore.tmpDir", to: "<directory>", class: "chart", stage: "workload-platform", impact}` when both
  object stores restart once for a place for temporary files, as in the move to 0.18.0
  ([managed-object-storage.md](managed-object-storage.md#the-size-of-a-large-bucket)). A move from a later release in which only the customers' store restarts,
  for [the pace of its count](managed-object-storage.md#how-long-a-count-takes), has the same object with the name `objectstore.countIops` and
  `to: "<n> disk operations per second"`. `upgrade.changes` holds `{cluster: "pc-platform", name: "controlPlane.memory", from: "4 GiB",
  to: "6 GiB or more", class: "refused", blocking}` while a control plane machine, in the settings or as it runs, has less than an
  upgrade needs; the same text is in `upgrade.blocking` as `controlPlane.memory: ...` and is the reason of the
  `409 upgrade_refused` of a run with `targetBom` ([managed-services.md](managed-services.md#memory-of-the-control-plane)). `changes` holds
  `{cluster: "pc-platform", name: "access.argocd", from, to, class: "chart", stage: "workload-platform", impact}`
  when `spec.access.argocd` differs from what a run built (`status.argocdUrl`, `status.argocdSources`): `from` and
  `to` are the URLs (`to` empty: the address is removed; both equal: only the sources change), and `impact` says
  whether ArgoCD restarts, the address MetalLB announces and the networks let in. It holds
  `{cluster: "pc-platform", name: "announcers", from, to, class: "chart", stage, impact}` when the
  next run names other groups to answer for the load balancer addresses (`from` "the machines of every group", `to` "the
  machines of system"), or changes machines of a group that answers (both the same). `stage` is `cluster` when it changes
  machines, else `workload-platform`. `from` is what answers on the platform now, which can differ from
  `status.clusters[].announcers` after a run that was cancelled or on a restored database. The row is in `upgrade.changes` when the upgrade does it; an upgrade alone has none. It holds
  `{cluster, name: "object-store", to, class: "added", stage: "workload-platform", impact}` while the settings enable
  the store pair, the BOM has it and no apply has finished with it yet. It holds
  `{name: "databases.<engine>", from, to, class: "record only", stage: "register", impact}` (from v0.18.0) while the apply puts a
  database engine on sale or takes it off: `from` and `to` are `not on sale` and `on sale`, by what the databases provider says now and
  what `spec.databases` asks for, and `impact` says when no price rule matches its databases. Stage `register` writes it, and a run that
  fails in a later step does not take it back. Both are `not on sale` when the settings sell an engine of which the provider lists only
  versions out of support. The row is there for a new installation too. It also holds
  `{cluster, name: "sandbox", from, to, class: "machines", stage: "cluster", impact}` with
  `{name: "sandbox-pool", class: "site"}` and `{name: "sandbox-access", class: "site"}` while `spec.sandbox` differs
  from what a run built (adding lists the machines per node, the pool and the ACL row or token; `to: "off"` lists what
  is deleted; another placement than the built one is `class: "refused"` with `blocking`),
  `{cluster, name: "sandbox-certificate", from, to, stage: "workload-platform", impact}` (no `class`) while the
  certificate a run made for sandbox-proxy (`status.sandbox.certificate`) is one the next apply replaces: marked as
  a certificate authority (made by 0.12.0-rc.1 or rc.2), for another domain than `spec.sandbox.domain`, or within 30
  days of its end; `impact` gives the reason and says that clients must fetch the new certificate,
  `{cluster, name: "sandbox-functions", from, to, class: "chart", stage: "workload-platform", impact}` while the
  settings switch functions on or off or name another `portalURL` or `portalCA` (`to: "on (portalCA <first 12 hex of
  its sha256>)"` for the CA alone; both replace sandbox-proxy's replicas; `to: "on (<portalURL>)"` lists what is rendered,
  the wake token and, with `separate`, the address the fence opens; functions that stay as they are have no row, since
  an apply keeps the wake token and does not replace sandbox-proxy's replicas; `to: "off"` says what is deleted and
  that it is refused while a function exists; the `sandbox` row to `off` then also says that every running interval
  of the functions is ended first), and
  `{name: "pve-api-rule", to, class: "site", stage: "seed-vm", impact}` while the cluster firewall of
  Proxmox does not hold the rule `proxcloud:pve-api:<installation>` as the settings name it (a platform
  installed by 0.8.x, or a rule deleted or changed by hand): the run writes that one rule in stage 3.
  The route reads the cluster firewall rules with the portal token for it; when they cannot be read the
  entry is left out, and it never blocks. The same entry is added to `upgrade.changes` and
  `replacement.changes`. `newer` is this release's own BOM (`release`, `sha256`) when the
  installed platform is on another one. An installed BOM this release does not
  carry (its own and those of earlier releases from 0.8.0 on; not one of a build
  of `main`) blocks with `bom_unsupported`.
  `upgrade` is the plan of the move to this release's BOM; it is absent when the
  platform is on it. `?target=` names the BOM to plan for and takes the same
  values as `targetBom` below (`400 invalid_target` otherwise).
  While an upgrade toward the BOM of an earlier release is in progress,
  `upgrade` is that move and `replacement`, of the same shape, is the move to
  this release's BOM in its place (with its own `allowed`, `blocking` and
  `confirm`); it is absent otherwise.
  `upgrade` is `{from, to, allowed, inProgress, confirm, changes, blocking, seedBackup}`:
  - `changes[]` lists every difference of the two BOMs:
    `{cluster, name, from, to, class, stage, wave, impact, blocking}`. `class` is
    `chart` (the run syncs a new chart version in `stage`, at `wave`),
    `added` (a component the target BOM adds that an upgrade may add: a
    chart marked `feature` that is rendered only for settings that ask for
    its feature (of ours, `objectstore`, or a third-party chart on the move
    allow-list), the `services-gateway` with `objectstore`, and the
    `barman-cloud` plugin; every other added component is `refused`),
    `record only` (nothing of the platform is synced for it), `refused`, `seed` (the entry `seed.k3s`, from and to a
    k3s version: stage `seed-k3s` replaces k3s on the running seed VM), or `site` (a write on the site outside the
    platform's clusters: the entry `pve-api-rule` above, which is no difference of the BOMs, and next to a `seed`
    entry the four things that stage writes on the seed: `seed-k3s-job`, `seed-etcd-snapshot`, `seed-k3s-config`
    (the k3s config drop-in without leader election), `seed-k3s-binary` (its `impact` gives the way back by hand),
    each with what and where in `to`).
    `impact` says what the change restarts or rolls; a refused change has
    `blocking`, its reason, instead.
  - `allowed` is false when one change is refused or the target is a `-dev` BOM,
    with each reason in `blocking`. This release moves a platform only when the
    BOMs differ in `release`, `tenantCharts`, the versions of the product's
    own charts (`proxcloud-platform` as `capi`, `capi-tenant` and `platform`;
    `proxmox-kamaji-cluster` as `pc-platform`) and an allow-listed third-party
    chart (`thirdPartyMoves`: cert-manager on the seed and the platform cluster;
    on the platform cluster `cilium`, `cnpg`, `barman-cloud`, `kamaji-crds`,
    `kamaji`, `kamaji-etcd`, `proxmox-csi` and `mariadb-operator`), each new
    version listing the old one in `upgradeFrom`, its values changed only by the pair's sanctioned delta
    (`thirdPartyDeltas`), and in `seed.k3s` when the target's version is newer by
    a patch, by a k3s build (`+k3sN`) or by exactly one minor. An allow-listed
    third-party chart moves only in a pair with no `seed.k3s` or machines row;
    the tenant charts are record only. An added component is class `added`
    when it is `barman-cloud`, a chart marked `feature` of ours, with
    `objectstore`, or on the allow-list, or the `services-gateway` with an
    `objectstore` component in the BOM. `seed.k3s` is
    refused when the target is older ("k3s never goes back"), more than one minor
    ahead ("one minor at a time: go through 1.<n+1> first"), or the same version
    with another sha256 or URL. Everything else is refused: `kubernetes.version`,
    `kubernetes.nodeImage`, `seed.image`, `images.kubeVip`,
    every `capi.*` provider (`images.capmox` and `images.clusterctl` are `provider
    image` rows, allowed), every other third-party chart, and a
    component that is added, removed or changed in anything but its chart
    version.
  - `confirm` is the phrase a run that starts the upgrade must carry, present
    when it is allowed and not started. `inProgress` is true once a run toward
    `to` has started and none has succeeded (`status.targetBom`). `carried` (`release`, `sha256`) is present with
    `inProgress` when `to` is this release's BOM and took the place of the unfinished target of an earlier
    release, which it names: while the platform cluster's machines are being replaced, a later release whose BOM
    names the same Kubernetes version, node image, kube-vip and k3s continues the upgrade by itself, and the next
    apply records `to` as `status.targetBom`
    ([managed-services.md](managed-services.md#failure-retry-cancel-and-remove)).
  - `parts`, on a move that replaces the platform cluster's machines (entries of kind `machines`): its two actions,
    `[{id: "seed"|"platform", done, allowed, confirm, blocking[]}]`. `allowed`, `confirm` and `blocking` of the
    upgrade are then those of the platform part, the apply without a `part`. The seed part's phrase is `upgrade
    <name> to <release>`; the platform part's is `upgrade <name> to <release> and replace its machines`, present
    until the roll has begun (`status.clusters[0].roll`), also while `inProgress`. For such a move the route reads
    the site and adds to the platform part's `blocking` every pre-check that fails, each `<code>: <message with its
    fix>`: `node_image_missing`, `capacity_short`, `drain_blocked`, `platform_unhealthy`; `seed_not_upgraded` needs
    no read. `changes` then begin with the entry `roll` (there is no way back), and carry one entry `roll/<unit>` per
    unit (kind `machines`: what stops while it is replaced) and one `roll-vm/<unit>` (kind `site`: the VM cloned and
    the VM deleted), with the decision "one more machine first" or "deleted first" of this read.
  - `seedBackup` is the preflight row `seed-backup`, read for this request, on a move that has a `seed` entry and
    has not started: `ok` when an archive was seen, `warn` otherwise (also where the portal cannot see the seed's
    backups, which is most sites). While it is not `ok`, `blocking` also carries `seed_backup_missing: the portal
    saw no backup of seed VM <id> younger than 24 hours, and on most stores it cannot see one (the seed-backup row
    says where). Check in Proxmox that there is an archive of this seed VM, made after the seed VM was created and
    younger than 24 hours (vzdump <id> makes one), then confirm it (seedBackupTaken).` This one line leaves `allowed` and `confirm` as they are: the run answers it with `seedBackupTaken`.

- `GET /installations/{id}?live=1`: the installation with `live`
  (`phase`, `components[] {name, cluster, sync, health}`, `groups`, `error`, `code`),
  read from the seed's ArgoCD for this request and never stored. `live.phase`
  is `degraded` when the stored phase is `ready` and the seed does not answer,
  lists no Application, or one is not Synced and Healthy. When the seed could
  not be read, `live.code` is `seed_api_unreachable` and `live.error` says
  whether its API does not answer or refuses the stored credential, with the
  seed's address, VMID and node. The stored phase stays `ready`: a seed that
  went down shows only here. `live.groups` (from v0.17.0) is how many machines
  each node group has now, by group, on a platform with an autoscaler; it is
  absent on any other and when it could not be read.
- `POST /installations/{id}/runs` `{kind: apply|remove, rev, confirm, targetBom, seedBackupTaken, part, rotateFunctionWakeToken, deleteData}`: `202 {runId}`. A run
  and its durable job (`platform.run/v1`, key `platform-run-<runId>`) are
  written in one transaction. Send the installation's `rev` from the settings you reviewed, including when retrying or upgrading.
  A stale `rev` returns `409 rev_conflict` without starting a run: read the settings and plan again.
  Clients that omit `rev` on an apply use the settings read at the start of that request.
  The API returns `409 run_active` while another run of the installation is not finished, and `409 bom_unsupported`
  when the installed BOM is not one this release carries. Without a GitHub integration, an apply checks the `images` row
  against the requested BOM before it queues a run. A blocked image or a missing template whose
  pinned image cannot be verified and read anonymously returns `409 preflight_failed`. The run
  checks again in stage 1. An apply on an installed platform runs with
  the installed BOM (the run's `bom`), also when this release's own is another.
  `targetBom` makes an apply an upgrade. It is the sha256 of this release's own
  BOM (`400 invalid_target` for any other value, and on a remove; `409
  bom_installed` when it is the BOM the platform is on and no upgrade is in
  progress: there is nothing to upgrade, whatever `confirm` says), and `confirm`
  must then be the plan's `upgrade.confirm`, `upgrade <installation name> to
  <release>` (`400 invalid_confirmation`). A move the plan does not allow is
  `409 upgrade_refused` with `details.reasons`, the plan's `upgrade.blocking`.
  A move that replaces the seed's k3s (a `seed` entry in the plan) starts only with a backup of the seed VM: the
  route reads the `seed-backup` row, and unless it is `ok` the answer is `409 seed_backup_missing` with the plan's
  sentence. `seedBackupTaken: true` says the operator checked in Proxmox that an archive of this seed VM exists, made after
  the seed VM was created and younger than 24 hours (the usual answer: the portal cannot see the seed's backups on
  most stores): the run starts without
  the read, and records it (`seedBackupTaken` on the run, and a change line in the audit entry of the request). It
  is ignored on every other run; a Retry of a started upgrade needs neither.
  `rotateFunctionWakeToken: true` makes an apply mint a new wake token of functions in place of the one every apply
  keeps: the run writes it, sandbox-proxy's replicas are replaced one at a time to read it, and the provider takes it
  in stage `register`. With `publicEdge`, this also rotates its separate bearer before the public pods roll.
  A Retry keeps the tokens it minted. Only an apply of an installation whose
  functions a run built and whose settings keep them takes it (`409 no_function_wake_token` otherwise, also on a
  remove and on `part: "seed"`, which ends before the token is made); it is recorded on the run
  (`rotateFunctionWakeToken`) and as a change line in the audit entry.
  `deleteData: "delete the data"` is the operator's approval to delete the data of a stateful feature this run
  removes or switches off (without it `409 object_store_preserved` answers a Remove while anything is recorded of a
  store, and an apply whose settings no longer enable a recorded pair; `409 registry_preserved`, with the names of the
  functions that run its images, a Remove while a container registry is recorded; `409 vault_preserved` a Remove while
  a Vault is recorded). A Remove of a platform with a published Vault also needs its export: `details.projects` of the
  `409 vault_preserved` names the projects that use it, and `details.confirm`, once nothing else is missing, is the
  `confirm` to send ([steps](managed-vault.md#remove-a-platform-that-has-a-vault)). The approval is
  recorded on the run (`deleteData`) and as a change line in the audit entry. It changes nothing for an apply whose
  settings keep the store pair enabled; a Remove with the approval deletes the data. An apply that switches the stores
  off sets their provider `DISABLED` first. What was deleted is no longer billed
  ([managed-services.md](managed-services.md#what-a-remove-ends)). While a run holds the provider disabled,
  `PUT /api/v1/admin/service/{id}` refuses a change to the connection (endpoint, registry host, region or secret).
  A store or registry cannot be switched back on (`409`). Once `config.platformDataGoneAt` is set, only a new install
  can bring that provider back. A provider marked `config.platformReplaced` belongs to the operator: runs leave it alone,
  it is at the Proxmox provider that its own `proxmoxServiceId` names, and `config.cluster.gpuNodeGroups` is what the operator saves.
  Both marks are read only. The first Remove disables the sandbox provider wherever it points. If you switch it on
  afterwards, repeating the Remove leaves it on.
  `part: "seed"` makes the apply the first of the two actions of an upgrade that replaces machines (the plan's
  `parts`): its run has the stages `validate` to `seed-platform` only, ends succeeded with `status.targetBom` still
  set, and has `part: "seed"`. Any other value, and `seed` on an apply that is no such upgrade, is `400 bad_part`.
  Without `part` such an apply is the platform part. While its roll has not begun the route makes the plan's read
  again and answers `409` with the first failed pre-check's code (`node_image_missing`, `capacity_short`,
  `drain_blocked`, `platform_unhealthy`) and all of them in `details.reasons`, before it looks at `confirm`; a
  reason of the plan itself (`seed_not_upgraded`) is `409 upgrade_refused`. `confirm` must then be the platform
  part's phrase, whether the apply starts the upgrade (`targetBom`) or continues it (none). The run carries the
  units replaced delete-first as `deleteFirst`. Once the roll has begun an apply takes neither.
  The run's `bom` is the target and `fromBom` the installed BOM; the installation
  records the target as `status.targetBom`. It goes away when that run ends in stage `validate`, which changes nothing. Else, until a run succeeds,
  every apply (Retry) continues to that target without `targetBom` or `confirm`,
  and the installed BOM as `targetBom` is `409 upgrade_refused`: nothing goes
  back. `status.bom` names the BOM the platform left until the last stage of a
  run has passed; `status.components` say per component what has moved. A later
  release may replace a target that was not reached: its own BOM as `targetBom`
  is accepted when both the installed BOM and the unfinished target may move to
  it. Without the runner (it starts only when
  `PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED=true` too) the route answers
  `409 platform_disabled`; the reads below still work. A plain remove is
  `{"kind":"remove"}`. `confirm` is optional, belongs to a remove only and asks
  for more: when it is sent it must be `remove <installation name>`, or one of the two texts for a Vault
  (`400 invalid_confirmation` otherwise, also on an apply without `targetBom`). With it, a remove whose seed VM is gone deletes the VMs of pool
  `proxcloud-system` tagged `pc-platform-<id>` and the recorded volumes, and a
  remove whose workload cluster does not answer goes on without checking for
  tenants. `remove <installation name> and its lost platform` asks for the same and gives up a recorded Vault without its
  export; the run (`lostPlatform`) deletes only when the seed VM is gone and the cluster does not answer, else it fails
  `vault_preserved` ([steps](managed-vault.md#remove-a-platform-that-is-lost)). Without a `confirm` the first fails `seed_lost` and the second is retried,
  then fails `workload_api_unreachable`. A remove started again after an
  earlier one finished the cluster part and deleted the seed VM needs no
  confirmation.
- `POST /installations/{id}/removed-provider/{serviceId}` (`service:manage`): resolve a disabled managed store or registry
  after an earlier Remove erased its keys. `{"confirm":"end billing for {serviceId}"}` confirms the data is gone,
  archives that provider's rows and ends charges now. `{"confirm":"keep {serviceId}"}` keeps its data billed and marks
  it as the operator's. Substitute the provider id in both places. Returns `200` with `serviceId`; `400` for another
  phrase, `404` for an unknown installation or a provider it does not own, `409` unless the installation is `removed`
  and the provider is a disabled store or registry not yet marked gone. This does not contact or delete a store.
- `GET /installations/{id}/runs[/{runId}]`: the newest runs, or one, with
  their stages (`state`, `retries`, `refused`, `deadline`, `items`, `code`,
  `message`, `receipt`). A run whose job ran out of attempts reads `failed` with code
  `job_dead`; a cancel not honoured yet reads `cancelling`. A run that fails
  before its stages run again (`portal_changed`, a provider that is gone) sets
  the stage it stood at `failed` with the run's code. `items` are
  `{id, state, message}`: the checks of stage 1, the Applications of stages 6
  and 9, the node templates (`template-<vmid>`: `ok` or `not checked`) and
  machines of stage 7, and in a remove what was deleted, left or not checked
  (`tenants`, one item per machine, `cluster`, `volume-<name>`, `volumes`,
  `vm-<vmid>`, `cds`, `token-capi`, `token-csi`, `secrets`). A stage keeps its items when it is done.
  A remove deletes the two platform tokens `capmox@pve!capi` and `csi@pve!csi` the root command of
  step 2 made for the installation, when each carries its comment `proxcloud:<installation id>`, with
  the ACL rows the portal token may modify (its `ProxCloudKubeToken` `User.Modify` on the group
  `proxcloud-kube` lets it list and delete the two users' tokens; the rows on `/`, `/pool/proxcloud-system`
  and `/pool/proxcloud-seed` are not listed to it and stay in Proxmox's `user.cfg` until its next write,
  harmless lines Proxmox warns about; the next install's root command makes that write); a token with
  another comment is left and its item says so; a token already gone is `gone`; a portal token that
  may not list them is `not checked`. Any other failure is `platform_token_delete_failed` at
  `remove-seed`.
  On a run that replaces machines stage 7 has `progress` `step n of m`, one item per machine with its unit and
  where it stands, and the receipt field `rollChecked` (the last step whose comparison was read). A Node object
  the run deleted because no Machine owned it is the item `node/<name>` with state `deleted`, kept until the run
  ends; the audit log has an entry for it.
  Stage 9 fails with `argocd_address_unavailable` when the spec names an ArgoCD address and MetalLB did not give it
  to the platform cluster's `argocd-server` Service before the wave's deadline; the message names the Service that
  holds it when one does.
  A run fails with `sandbox_refused` when the settings ask for another placement than the one a run built, the
  run's BOM has no sandbox chart, the settings ask for functions under a sandbox chart without them, or the settings
  switch sandboxes off while their provider is live. It is refused at stage 1, before anything is written, and the
  installation keeps the phase it had (`ready` stays `ready`); a provider set live while the run was on its way is
  refused at stage 7, and the installation reads `failed` like after any other failed run. Stage 7 also fails with
  `sandbox_refused` when functions are switched off while the sandbox provider holds a function, or a run must end
  the functions' running intervals and this build has no way to, and with `sandbox_access_failed` when Proxmox
  refuses the pool, the ACL row or the token of the sandbox machines; nothing of the cluster was changed in either
  case.
  An upgrade run has `fromBom`; its codes `unexpected_rollout`, `capacity_short` and `rollout_stalled` (stage 7) and
  `tenants_unhealthy` (stage 9, and stage 7 between two units of a replacement of machines), and `etcd_stopped` of any apply (stage 9), are in
  [managed-services.md](managed-services.md#upgrade-between-boms).
  A Kubernetes `401` or `403` from the seed or the platform cluster is counted
  in `retries` and tried again, because an API server answers so while it
  starts; `refused` is how many looks on end ended so (absent when none), and
  the fifth fails the stage with its code and the server's text.
- `POST /installations/{id}/runs/{runId}/cancel`: the runner stops at its next
  claim or write; the run ends `cancelled` and the installation `failed`.
  Nothing is deleted. In stage 9 it waits a minute or two while etcd stands between two voting members and three, and while the API servers
  of a tenant cluster are being replaced (stage 11 too).

- `GET /installations/{id}/seed-kubeconfig` (`admin:service:manage`, although
  a GET): `{kubeconfig, expiresAt}`, a kubeconfig of the seed with a one-hour
  token of its `proxcloud-portal` service account (cluster-admin). Nothing
  stores it. The audit entry (`BREAK_GLASS`) has the actor, the installation
  and the expiry, never the token, and is written before the answer; `409
  no_seed` without a ready seed, `502` when the seed issues no token, `503`
  when the API has no audit service (no token is asked for). The answer
  carries `Cache-Control: no-store`. The entry's `operation` is
  `seed-kubeconfig`.
- `GET /installations/{id}/platform-kubeconfig` (`admin:service:manage`,
  although a GET): `{kubeconfig, expiresAt}`, a kubeconfig of the platform
  cluster with a one-hour token of its service account
  `kube-system/proxcloud-break-glass`. The route reads the cluster's admin
  kubeconfig and CA from the seed, writes that account, a ClusterRole and a
  Role in `argocd` with their bindings on the cluster (all named
  `proxcloud-break-glass`; written again by each call), and asks the cluster
  for the token. The admin kubeconfig is never returned. The token reads the
  cluster without its Secrets and may forward a port in `argocd` and read
  `argocd-initial-admin-secret` there; it changes nothing
  ([managed-services.md](managed-services.md#8-credentials-and-the-seed-backup)
  has the rules and what they do not limit). Nothing stores it. Audit entry,
  order, `no-store` and `503` as for `seed-kubeconfig`, with `operation:
  platform-kubeconfig`. `409 no_seed` without a ready seed; `409 no_cluster`
  when the seed holds no admin kubeconfig or CA of the cluster yet; `502
  seed_api_unreachable` when the seed does not answer; `502
  workload_api_unreachable` when the cluster refuses a write or the token, or
  grants the token for longer than the hour.
- `POST /installations/{id}/seed-credential/rotate`: creates the service
  account's next token Secret (`proxcloud-portal-token-g<n>`, one above every
  one on the seed), checks that its token is cluster-admin, stores it, then
  deletes the older token Secrets, which revokes their tokens. `409 run_active`
  during a run, `409 no_seed` without a ready seed, `409
  seed_credential_rotating` while another call replaces the credential of the
  same installation, on any API replica, and `409 rev_conflict` when the
  installation changed meanwhile: these change nothing. A rotation that stops
  before the new token is stored deletes the Secret it created, and no other. A
  `502` means the rotation did not finish:
  `status.seed.tokenSecret` names the stored credential, and a second call,
  or stage 6 of the next apply, deletes every other token Secret. When the
  seed refuses the stored credential, the message of the `502` (here and of
  the two kubeconfig routes) names the token Secret and the section of
  [managed-services.md](managed-services.md#when-the-seed-refuses-the-stored-credential)
  that brings it back. A rotation
  that finished writes one audit entry of its own, action `ROTATE_CREDENTIAL`
  on the installation, with `fromSecret` and `toSecret` (the two Secret
  names) and never a token; the generic `CREATE` entry of an admin `POST` is
  not written for this route. A rotation that answered `502` after the new
  credential was stored writes the same entry with `outcome: FAILURE` and both
  names (older token Secrets may still be on the seed); a `502` that stored
  nothing, and every refusal, writes none.
- `POST /installations/{id}/kubernetes-version` (v0.9.0; no body): offers the Kubernetes version of the installed BOM
  on the installation's Kubernetes provider. It reads the templates of the Proxmox cluster, publishes nothing and
  overwrites nothing. When a node image of that version is published on every node the platform cluster uses, the
  answer is `{version, line, offered, serviceId, versions}`: `line` is the value written to
  `config.cluster.versions[version]` (the newest published copy per node, `pve1=9212,pve2=9213`), `offered` is false
  when the provider already names that version (its line is kept, whatever it is), `versions` is the provider's map
  afterwards. `409 node_image_unpublished` with `details.version` and `details.missingNodes` when a node lacks a
  published copy; `409 no_provider` before the first install; `409 bom_unsupported` when this release does not carry
  the installed BOM; `502 pve_unreadable` when Proxmox did not list its templates. An answered call records the
  version in `status.kubernetesOffered`. Stage 10 of an apply does the same for a version not recorded there, so a
  version removed from the provider afterwards is offered again by this route only. A change is in the audit log with the provider's versions before and after. Not verified on a lab
  ([managed-services.md](managed-services.md#what-a-tenant-can-use-after-the-install)).

An apply runs `validate`, `images`, `seed-vm`, `seed-api`, `seed-identity`,
`seed-platform`, `cluster`, `workload-access`, `workload-platform`, `register`
and `done`; a remove runs `remove-cluster`, `remove-seed` and
`remove-secrets`, and fails `tenants_exist` while tenant clusters or databases
run on the platform. Stage 10 (`register`) creates the Kubernetes and Databases
providers, or adopts the rows that carry `config.platformInstallationId`; on
an adopted row it rewrites `config.argocd`, `config.namespacePlacement`,
`config.cluster.pveApiUrl`, `config.cluster.proxmoxServiceId` (from v0.18.0: the installation's own Proxmox provider),
`config.cluster.controlPlaneRequests` (true while the `kamaji` group autoscales: new
control planes state the CPU and memory they need; a `PUT /api/v1/admin/service/{id}` does not change it, nor
`config.reservedPlatformMemory` and `config.sandbox.maxMachines` of the Proxmox provider),
from v0.19.0 `config.cluster.gpuNodeGroups` (true once the run's BOM pins a CAPMOX build that attaches GPUs, from `v0.9.2-pc.5` on;
with an older one the key stays as it is, and a `PUT` does not change it on a row of an installation. `config.notOffered` is the operator's, and no run writes it),
`config.database.{egressFence,backup,lbAddressPool,storageClasses}`,
`config.database.engines.postgresql.replicas` (`[1, 3]`; before v0.17.0 `[1]` when the dbaas group
spans fewer than three PVE nodes), `config.database.scheduling.{zoneKey,antiAffinity,machines}` (from v0.17.0, by the
Proxmox nodes and machines of that group; the block's other keys stay), on a platform that runs MariaDB
`config.database.mariadbStagingGi` (from v0.18.0: half of the disk of the `dbaas` machines, unless somebody set another figure
than the one of the run before, which is in `config.database.mariadbStagingGiByRun` and which no `PUT` changes) and
`config.database.engines.mariadb.closed` (`true` unless `spec.databases.offer` names the engine; the whole entry when the row has none;
a Remove sets it to `true`),
the kubeconfig, the object store's
`secret.adminAccessKey` and `secret.adminSecretKey` and the database row's
`secret.backupAccessKey` and `secret.backupSecretKey` when the body carries them
(sealed; a re-apply after a Remove mints new keys), and leaves the name,
the status and every other key. With `spec.objectStore` enabled the database
body carries `config.database.backup` (`platformManaged: true`, endpoint the
internal store's in-cluster Service in the BOM's store namespace, bucket
`cnpg-backups` as the base name each project's own bucket is derived from, no
prefix, `storeNamespace`, path-style) and the
internal store's admin credential in the row secret (`secret.backupAdminAccessKey`
/ `secret.backupAdminSecretKey`); without object storage it carries no backup
block and adoption clears a stored one, with its secret keys. Each project's
backups use its own bucket (`cnpg-backups-<projectId>`) and limited user on the
internal store, created when its first database needs one. A provider row's `config.database.backup.platformManaged`
counts only beside `config.platformInstallationId`; an operator row's JSON cannot opt in,
and an egress fence beside an operator-configured backup store is named in `configNotes` on the row, and so is an operator's
store without `config.database.backup.adminApiUrl`, where all databases hold one backup key
(`Validate` still refuses that provider when built). A body the provider validation refuses fails
`provider_conflict`; an object-store row refused by its live connection check
is `ErrObjectStoreUnavailable`, and stage 10 waits and retries it instead. A
remove sets both providers `DISABLED` and does not delete them; a later apply
adopts them and leaves them `DISABLED`. A seed of `mode: existing` is refused when
the installation is saved and by the `spec` check. A run's job is never replayed through
`/admin/durable-jobs` (`409`): a new run is the retry. None of the stages after
`seed-identity` has run against a real cluster yet.

## Admin API — `/admin-api/v1`

A machine-to-machine surface (`internal/platform/adminapi`). Authenticated with an
`hmac_keys` SigV4 signature or an admin-api-realm JWT (see the gate in
`docs/auth.md`). Distinct conventions from the customer API:

- **snake_case** field names, non-null fields only.
- **Entity** responses: `{ "data": { ... } }` (`200`, or `201` on create).
- **List** responses: `{ "data": [ ... ], "next_marker": "<id>" }` (`next_marker`
  omitted on the last page).
- **Error** responses: `{ "error": { "code": "<CODE>", "message": "<text>" } }`.

### Metal port

`POST /metal/leases/{id}/port` (`project_id`, `generation`, `revision`, `action` =
`attach` or `detach`, `evidence_ref`) records whether a leased physical machine
shall reach the network of its project: `201`, or `200` for an exact retry, with
the port. The change itself runs in the background. `GET /metal/leases/{id}/port`
shows `stage_wanted`, `stage_seen`, `verified`, `fault`, `check_error` and, for a
delivered rental whose open port is not confirmed, `network_down: true`; `404`
when the lease has no port. A stale revision, a lease in another state or a failed
check is `409`. The routes are there with `PROXCLOUD_METAL_A_ENABLED`; an attach
also needs the site file. See the [Metal guide](metal-a.md#attach-and-detach-the-machine).

### New Proxmox servers

Both `/admin-api/v1/metal` and `/api/v1/admin/metal` expose these routes only when
Metal is enabled and the site file has a [`hosts` section](metal-a.md#site-file-wire-and-engine).
Use an Admin API credential on the first mount or `admin:service:manage` on the
console mount. Customer and project credentials cannot use either mount.

| Method and path | Body | Success |
| --- | --- | --- |
| `GET /hosts` | — | `200`, newest first; `limit` defaults to 50, max 500. Pass the returned `next_marker` as `marker`. |
| `GET /hosts/{id}` | — | `200` |
| `POST /hosts` | `node`, `serial`, `address`, `data_mac`, `bmc_address`, `system_id`, `bmc_username`, `bmc_password` | `201`, starts the check |
| `POST /hosts/{id}/install` | `serial`, `root_disk`, `check` | `202`, starts installation on the approved disk |
| `POST /hosts/{id}/join` | Empty | `200`, closes the node for placement before the installer host joins it |
| `POST /hosts/{id}/test` | Empty | `202`, starts the tenant network test or returns the one already running |
| `POST /hosts/{id}/open` | Empty | `200`, opens placement once the test and live checks pass |
| `POST /hosts/{id}/stop` | `reason` (1–500 printable characters; do not include secrets or raw logs) | `200`, records an installer failure without reopening placement |
| `POST /hosts/{id}/retry` | Empty | `202`, starts a new check or resumes the join |
| `POST /hosts/{id}/cancel` | Empty | `200`, discards enrolment without touching power |

Both mounts return only hosts of the configured site and provider. Responses use the
Admin API envelope (`data` on success, `error.message` for a refusal). The host includes its identity and
state, whether it is `closed` for placement, the current maintenance `step` and
`waiting_for` when applicable, timestamps and actor IDs, `found` (check number,
time, hardware, MACs and disks), and `test` (state, step, message and leftovers).
The BMC login is write-only; the root password hash and the installation media URL
are never returned. Successful changes are audited as `PROXMOX_HOST`; repeats
that do not change anything are not audited.

The normal states are `checking`, `checked`, `installing`, `installed`, `joining`,
`testing`, `tested`, and `open`. A server can also be `stopped` or `cancelled`.
Invalid bodies, including unknown fields, return `400`. Enrolment also returns `400` for the reserved inventory names
`all`, `ungrouped`, `localhost`, `pve` and `mgmt`; choose a name not used by any host or group in the site's installer
inventory. Unknown hosts and routes that are disabled return `404`. If live data cannot be read from Proxmox or the
install engine, the API returns `502` without upstream diagnostics.

`409` explains why the request cannot proceed:

- **Any write:** maintenance jobs are off, or the database restore fence has not been cleared.
- **Enrol:** another new node is in progress, the identity is already in use, or the address or name conflicts with a member. All registered clusters must be readable and online. The destination needs a member in `hosts.cidr`, `config.network.isolation` set to `evpn-per-project`, a default EVPN zone and an IPv4 network pool for the test VM.
- **Install:** the server is not checked, the chassis serial or check number is wrong, the selected disk is invalid or changed, any disk matches a cluster member, or the prepared installer image cannot be verified. The same approval can be repeated while installing.
- **Join:** the server is not installed or joining, or its name or address conflicts with a member. An already joined node must have been closed by the portal.
- **Test:** the host is not joining, testing or tested, the node is not an online member at its planned address, or the cluster lacks quorum. A request during a running test returns `202` without starting another VM.
- **Open:** the host is not tested, the test did not pass since it joined, the expected live member, quorum, nftables firewall or storage check fails, or the node has guests other than templates in `pc-templates`. The installer host checks guests outside the portal's view. Repeating an open succeeds without another change.
- **Stop:** the host is not joining or tested.
- **Retry:** the host is not stopped, or earlier work is still in progress. A retry never installs again on its own.
- **Cancel:** the host is busy, a join may still be in flight, it is already a member, or the engine record no longer matches or is busy. Repeating a cancel succeeds without another change.

### Metal stock

When a rental site is configured, operators can set machine engine parameters
(`PUT /metal/machines/{id}/engine`), set a project's rental limit
(`PUT /metal/projects/{id}/limit`, with `iso` to allow [its own ISOs](metal-iso.md)), and list stock (`GET /metal/stock`).
These paths are relative to `/admin-api/v1`. A successful write returns `200`;
an unknown machine or project returns `404`, and a conflicting machine state
returns `409`. BMC credentials are write-only.

All Metal routes also accept signed-in operators at `/api/v1/admin/metal/…` with
`admin:service:manage`, including reads. Without this permission, the console API
returns `403` in its own error envelope. Otherwise both APIs use the same request,
response and error formats. With Metal off, both return `404`.

- `GET /metal/site` returns the site settings, including only the URL of the install
  engine. If present, `hosts.iso` is only a file name, not the path on the API host. Without a site file, it returns `404`.
- `GET /metal/projects` lists each rental limit (`project_id`, `max_machines`),
  the current number of `rentals` that count against it, and in `iso` whether the
  project may install its own ISO.

`POST /metal/machines/{id}/prepare` inspects an enrolled machine, erases all its disks and makes it
stock; `POST /metal/machines/{id}/release-quarantine` with `evidence_ref` does the same for a quarantined
one. Both answer `202` with the work under way, also to a repeat, and `409` with the reason when the
machine is in another state or its node is not qualified. `GET /metal/machines/{id}/maintenance` shows the
step, what it waits for, the reason of a quarantine and the proof for each disk.

`PUT /metal/machines/{id}/identity` with `identity`, `qualification_ref` and, when the system disk was replaced,
`root_disk` corrects the record of a quarantined machine or of one that was never prepared.
`POST /metal/machines/{id}/retire` with `evidence_ref` writes such a machine off for good and ends the return that waits
for it, without a proof of an erase. Both answer `200` with the machine, and `409` with the reason while a customer or a
job has the machine, or after a restore of a database until `POST /metal/fence`. See [repair and write-off](metal-delivery.md#a-machine-that-was-repaired-or-cannot-be-repaired).

`POST /metal/leases/{id}/return` with `project_id` and `evidence_ref` records the authorized return of a
rental, or cancels its installation. It answers `202` with the receipt of the first return, also to a repeat;
the charge ends at its `recorded_at` and the erase follows. `POST /metal/leases/{id}/restore` with the same fields
gives a delivered rental that a port fault has quarantined back to its customer, with its disks and address. It answers
`202` with the receipt, also to a repeat, and `409` with the reason for any other lease, when a check fails, or when a
later fault is sent with an `evidence_ref` that is already in a receipt; the charge starts again at its `recorded_at`. `POST /metal/machines/{id}/adopt` with
`evidence_ref` gives the install engine a new record of a running rental after it lost its database. It
answers `202` with the work, and `409` when no delivered rental is on the machine. While the records of the
engine and the portal differ, `GET /metal/stock` carries the differences in `engine_disagreements` (a list of
sentences) beside `data`, and new work of the site waits. See the [Metal stock
setup](metal-delivery.md#rental-stock-setup) for request fields and stock rules.

`GET /metal/fence` compares the ledger with the engine and with the port VMs in Proxmox: `closed`, `closed_at`,
`reason`, `opened_at`, `opened_by`, `evidence_ref`, `engine_disagreements`, `port_differences` (lists of sentences) and
`work` (`machine_id`, `lease_id`, `step`, `started_at`). The portal closes it by itself after a restore of its database
or of the engine's; then nothing is changed at machines, ports and the engine. While the maintenance jobs are off the
engine is not asked, and `engine_disagreements` is empty. `POST /metal/fence` with `evidence_ref`
opens it again: `200` with the same fields, also to a repeat, `400` without the reference, and `409` with the reason
while the engine disagrees or does not answer. Both are there with `PROXCLOUD_METAL_A_ENABLED`. See [after a lost
database](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database).

With the Metal profiles on, `GET /metal/machines/{id}/bios` answers the BIOS attributes, the hardware draft, the
applied profile and the last changes (`404` before the first preparation). `POST /metal/machines/{id}/bios` with
`profile` and `version` answers `200` with the differences; with `confirm: true` and `evidence_ref` it starts the change
and answers `202`. `POST /metal/machines/{id}/bios/revert` does the same for the values found before the first change.
Both answer `409` with the reason when the machine is not in stock or the BIOS does not take the values. See
[Metal BIOS profiles](metal-gpu-profiles.md#change-the-bios-of-a-machine).

`POST /metal/machines/{id}/gpu-comparisons` records the result of every GPU card against a profile. The installation of
a rental with cards waits for one in the step `install_gpu_check`. See [GPU machines](metal-delivery.md#gpu-machines).

### Keyset pagination

Lists are keyset-paged by `_id` (`adminapi.go`):

- Query params: `marker` (the `_id` to start at, inclusive) and `limit`
  (`1..500`, default `50`).
- The server fetches `limit + 1` rows; if an extra row exists, its `_id` is
  returned as `next_marker` and the extra row is trimmed.
- To page: issue the request, then repeat with `marker=<next_marker>` until the
  response omits `next_marker`.

```
GET /admin-api/v1/users?limit=50
  -> { "data": [ ...50 users... ], "next_marker": "665f...e21" }
GET /admin-api/v1/users?limit=50&marker=665f...e21
  -> { "data": [ ...next page... ] }        # no next_marker => last page
```

A non-numeric `limit` is `400`; `limit > 500` is `400`.

### Route groups

Registered in `Handler.Routes` (`adminapi.go`):

| Resource | Routes |
|----------|--------|
| `users` | list, create, get, delete |
| `organizations` | list, create, get, update, delete; members list/add/remove/set-role |
| `billing_profiles` | list, create, get, update; activate / suspend / resume |
| `projects` | list, create, get, delete; provision |
| `bills` | list, get |
| `account_credits` | list, create, get, delete |
| `service_providers` | list, get |

A user delete (`DELETE /admin-api/v1/users/{id}`, and the operator console's `DELETE /api/v1/admin/user/{id}`) removes
the login first, outside any transaction, then the user's memberships of every organization and project, every
[key and token that acts as them](auth.md#when-a-person-is-deleted-removed-or-disabled) and the row in
one transaction, and refuses an organization's only owner (Admin API `409`, console `400` naming the organization). A
refusal changes nothing, except when the user became an organization's only owner while the delete ran: then the login
is already gone; give the organization another owner and send the delete again. How to get past a refusal, and what a
retry after a `502` or a failed database part does:
[reference/users.md](../web/admin/src/docs/content/reference/users.md#delete-admin-apiv1usersid). The console also refuses
a user who holds `OWNER` in any project (`400 User is in use for projects`); creating the project is not enough to block
deletion. If the user gains `OWNER` while the identity provider is removing the login, the database changes roll back.
Hand over the role before retrying.

Once deletion starts, the account cannot redeem promotion codes or use personal Vault sessions,
even if the identity provider has not finished removing the login. Deleting the account also removes its operator grant
on sites without an operator issuer. It never removes a grant in a separate operator realm.

`DELETE /api/v1/admin/user/{id}/credentials` (`admin:user:update`) ends every personal access token, project token, sandbox
API key and registry token of a user who stays, for example after you disabled the account in the identity provider. It
answers `{id, ended}` with the number ended. Service accounts and sign-ins are not touched.

A project delete (`DELETE /admin-api/v1/projects/{id}`) answers `202` and flags the project for the deletion job, as the
console's delete-now does. A repeat while work is already due returns `202` with no write or additional audit event.
A repeat during retry backoff or after an operator resolves a blocker queues another attempt for the next sweep and is
recorded in the audit log. `GET` answers `404` once the job is done. `409 PROJECT_DELETION_UNAVAILABLE` while the scheduler
is off. An organization delete (`DELETE
/admin-api/v1/organizations/{id}`) answers `204` and takes the memberships, pending invitations and custom roles with it;
it refuses with `409 ORGANIZATION_HAS_PROJECTS` while any project is in it and `409 ORGANIZATION_HAS_SSO` while it has a
configured identity provider or a domain claim. The operator console and the customer API run the same organization
delete and keep their `400` for both refusals. Semantics, what is kept and the locks:
[admin-api-delete-organization-project.md](admin-api-delete-organization-project.md).

## MCP — `/mcp`

A stateless streamable-HTTP Model Context Protocol endpoint
(`internal/platform/mcp`). The principal's realm (or an admin API key) selects a
toolset:

- **client tools** (`clients` realm, personal access token, or [project token](#project-tokens) within its limits) — read/act
  on the caller's own projects and billing: resources and costs, servers (create,
  power actions, backups, snapshots, protection, delete), volumes, Kubernetes clusters,
  databases, DNS records, S3 keys, load balancers (list), floating IPs, sandboxes, invites.
  See `tools_client.go`. `list_s3_keys` reads `GET /api/v1/project/{id}/s3-keys?secrets=false`: with that parameter
  the route leaves `secretKey` out of each key and writes no audit event.
- **admin tools** (`master` realm or an Admin API `pk.sk` key) — the operator
  toolset. See the `tools_admin*.go` files.

Each tool maps to a real REST endpoint and is dispatched in-process through the
full router, so authorization, DTO shapes, and audit are identical to a direct
API call; `TestMCPToolRoutesExist` (`internal/server`) checks every tool's route
against the router. The write rate limit counts that dispatched request and not the
call of `/mcp`, so a tool call is limited as the same request sent to the API would
be (`TestMCPToolCallsPassTheWriteLimit`): a read, including a read action POST and
an operator's read-only connection check, takes nothing; a write takes one request
of the bucket. The tool catalog is documented at
`/docs/reference/mcp-server` in the admin console.

A request to `/mcp` is answered with one `application/json` body, which no proxy
can hold back as it can an event stream; only `subscriptions/listen` answers
`text/event-stream`. A client that sends `Accept-Encoding: gzip` gets each
`application/json` answer to an accepted credential gzip-compressed (the tool list: about 60 KB, about 12 KB
compressed); the event stream is never compressed, because a compressor would hold
its events back (`TestMCPToolListIsCompressedNotTheStream`). Every answer of the MCP handler
(not the `204` to an `OPTIONS` request, nor the `413` to a body over the limit)
carries `X-Accel-Buffering: no`, `Cache-Control: no-cache, no-transform` and, once
the credential is accepted, `Vary: Accept-Encoding`. A client of protocol version 2026-07-28
may open a `subscriptions/listen` stream: it gets one event at once and then
stays open and silent, so a proxy that buffered the answer would hold that event
until the client gives up waiting (`TestMCPAnswersAreNotHeldByAProxy`). One user or
admin key may hold 20 of these streams open on one API pod; the next one gets a
JSON-RPC error (`-32000`). No
keep-alive is sent on the stream, so an edge with an idle timeout ends it.

`GET /api/v1/admin/update-check` (`admin:platform_config:read`) answers the state of the daily
[update check](update-check.md): `state` (`on`, `off`, or, set by the deployment or the build, `env_off`, `log`, `no_key`),
`endpoint` and `headers` (the exact request, with a new time, request id and token on each read), `nextAt`, `lastAt`,
`lastResult` (`ok`, `unreachable`, `http_<status>`, `bad_answer`; missing while there is no result of the check at `lastAt`), `noticeDismissed`, and, when a newer stable release is
known, `newerVersion` and `newerUrl`. `PUT` on the same path (`admin:platform_config:update`) takes
`{"enabled": bool, "noticeDismissed": bool}`, each optional but not both missing, and answers the new state. In the states
`env_off`, `log` and `no_key` it answers `409` with what sets them. A `PUT` waits for a request that is on its way, about 10
seconds at most. Both answer `503` until the API has read the state of the check, which it does right after its start. The audit event holds the two switches, not the
installation's id.

`GET /api/v1/admin/mcp/reach` (`admin:hmac_key:manage`; the console's API keys
page, "MCP endpoint") checks whether `/mcp` is usable from outside. The API asks
its own public URL (`PROXCLOUD_SELF_API_BASE_URL`) as a client does, so every
request passes the edge in front of it, and answers `{ok, checks}` with one row
`{id, status, message}` (`ok`, `warn` or `fail`) per request: `resource-metadata`
(the RFC 9728 document and the identity provider it names), one row per
metadata URL of that identity provider (id = the URL; the four a discovering
client tries; any answer passes, silence fails), `mcp-401` (`POST /mcp` without a
credential answers `401` with the `resource_metadata` pointer) and `mcp-stream`
(the time to the first byte of a `subscriptions/listen` stream, opened with the
caller's own bearer token, which goes only to that URL; a hop that buffers the
stream, or ends it before a byte, fails it). Each request waits at most 5 s; an answer slower than 1 s is a
warning. A caller without a bearer token (a signed request) gets `mcp-stream` as
a warning, not measured. No redirect is followed, and no key is tried. It runs
from the API's network, not from the agent's machine (`TestMCPReach`,
`TestMCPReachAnswers`, `TestMCPReachThroughTheAppRouter`).

The tools `delete_server`, `delete_volume`, `delete_kubernetes_cluster`,
`delete_database`, `delete_dns_zone` and `delete_sandbox` send `?type=` with their
delete, so a wrong id cannot delete a resource of another type (see "Deleting a
resource of one type" under [Route groups](#route-groups)).

## Error model

| Status | Meaning |
|--------|---------|
| `400` | Bad request — malformed body, invalid query param, or a rejected argument. |
| `401` | Not authenticated — missing/invalid token (empty body, `WWW-Authenticate: Bearer`). The valid session of a deleted account gets the error envelope instead, with the message `This account was deleted.` and without that header. On `/mcp` a refused credential gets the reason in `errors.message`, and only a request without one gets the RFC 9728 challenge ([auth.md](auth.md#rfc-9728-discovery-mcp-oauth)). |
| `403` | Authenticated but not authorized — e.g. wrong realm at the Admin API gate, or an MCP principal whose realm has no toolset. For a missing permission `errors.details` says which one ([below](#a-missing-permission)). |
| `404` | Resource not found. Also the answer, with or without a credential, for a path no route serves under any method (`not_found`; `NOT_FOUND` under `/admin-api/v1`); a path a route serves answers `401` without a credential, whatever the method. |
| `409` | Conflict — e.g. creating a resource that already exists, or a project `/init` cannot bring up. An operation on a server still being built answers `The server is still being created. Try again in a moment`. During control plane creation, `GET_KUBECONFIG` and `ROTATE_KUBECONFIG` answer `The control plane is still being created. Try again in a moment.` if the control plane or its Secret is missing. Both answers include `Retry-After: 10`: repeat the request after 10 seconds while that header is present. See [when to stop retrying a kubeconfig download or rotation](managed-k8s.md#downloading-the-kubeconfig). A `409` with `Retry-After` was refused before the request changed anything: send the same request again after that many seconds. The others that carry it are a create whose `Idempotency-Key` is still in use, a volume change, server delete or resize that waited a minute for other changes of its project, a network change that met the site's network lock, and a security group create or a rule add, edit or delete that met a busy firewall before its first write ([Route groups](#route-groups)). A `409` without the header gives no such promise. Missing or foreign projects, servers and clusters answer `404`. |
| `413` | The request body is larger than the route accepts (1 MiB unless the route has its own bound, see [configuration.md](configuration.md#server)). |
| `422` | An `Idempotency-Key` was sent again with a different request body or provider. |
| `429` | Too many mutating requests from this principal; `Retry-After` and the message say how many seconds to wait. The resource list (`POST /api/v1/project/{id}/resource`) and a call of `/mcp` itself are not counted; an MCP tool call is counted as the request it runs, and its `429` is the tool's error text ([configuration.md](configuration.md#server)). |
| `501` | The endpoint exists but the capability is **not enabled / not configured in this deployment** — the code path drives a subsystem (cloud orchestration, an external provider) that this deployment has not wired up. It is a deliberate "not implemented here" response, not a runtime error. |
| `503` | Something the answer depends on does not answer now. `Your access could not be checked right now. Try again in a moment.` means that the account, the membership, the role or the project could not be read: it is no refusal, what was asked for was not done, and the same request can be sent again. An attempt that a limit counts was made all the same: after a DNS verification or a DNS zone create that ended this way the next one waits for its cooldown (`429`), and the ownership proof stays usable. `The platform behind this service does not answer right now. Check the current state and try again in a moment.` means that the cluster that runs managed databases or Kubernetes did not answer. The request can have arrived all the same, so look before you send a create or a change again; a delete can simply be sent again. |

The customer API error envelope is `{"errors": {"code", "message"}}`; an error a
client can act on may also carry `errors.details` (an object, e.g. the project
`/init` 409 above). Clients must ignore details they do not know.

A number of a request whose unit is whole (a size in GiB, a count, a port, a TTL, seconds, days, a limit of a
quota) must be a whole JSON number. A fraction, a string or a value too large for an integer answers `400`, and
nothing is cut or taken as not sent. `10.0` is `10`.

### A missing permission

A `403` for a missing permission keeps its message and carries in `errors.details` (`rbac.Refusal`, the schema
`PermissionRefusal` of `/openapi.json`):

```json
{"errors": {"code": 403,
  "message": "You do not have permission to perform this action on this project: Delete projects",
  "details": {"code": "permission_missing", "permission": "project:delete", "description": "Delete projects",
    "project": {"id": "…", "name": "shop"}, "organization": {"id": "…", "name": "Example Ltd"},
    "role": "MEMBER", "roleIn": "organization", "grantedBy": ["OWNER", "ADMIN"]}}}
```

| Field | Meaning |
|---|---|
| `code` | `permission_missing`: the caller's role does not hold the permission. `not_a_member`: the caller is not a member of the organization. |
| `permission`, `description` | The missing key, and the key in words. Where a role would hold more than the caller's own (writing, giving, changing or removing it, the project role `OWNER` included), the first key the caller lacks. |
| `project`, `organization` | Where it is missing. `project` is absent for an action on the organization itself. |
| `role`, `roleIn` | The caller's own role, and where they have it: `organization`, `project` (a project `OWNER`) or `platform` (an operator, on `/api/v1/admin/**`). |
| `grantedBy` | The built-in roles of the organization whose holders can give the caller a role with the permission. `ADMIN` is left out when it does not hold the permission, or does not hold all that the caller's role does: only an `OWNER` changes that role. |

The details say which roles can help and never who holds them. The name of a project or an organization is the one its
members read everywhere, whatever its owner called it. A caller who may not see the project gets the same `404` as for one that does not exist. Where an
organization answers somebody who is not in it `403`, only `code`, `permission` and `description` are there. MCP tools return
the same body as their error text. An SSO refusal (`sso_*`), the E2B API and a caller of
`/api/v1/admin/**` who is no operator get no such details.

Unmatched routes and disallowed methods on the customer API still return the
`CustomHttpResponse` error envelope via `NotFoundHandler` / `MethodNotAllowedHandler`.
On the Admin API, errors use the `{ "error": { code, message } }` shape, an unmatched path
(`404 NOT_FOUND`) and a method its path does not serve (`405 METHOD_NOT_ALLOWED`, with `Allow`) included; that
holds for the methods the router knows (`GET`, `HEAD`, `POST`, `PUT`, `PATCH`, `DELETE`, `TRACE`, `CONNECT`,
`QUERY`), while any other method (one in lower case, say) still gets the customer API's `405`.
