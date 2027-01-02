# Authentication & Authorization

This document describes how ProxCloud authenticates and authorizes requests. It is
aimed at contributors working on the API, the admin surface, or the MCP endpoint.

## Model: ProxCloud is an OAuth2 Resource Server

ProxCloud validates OIDC tokens and never issues them. Identity lives in
an external OpenID Connect (OIDC) provider. The Helm chart bundles Keycloak by
default (`keycloakx.enabled: true`), but any standards-compliant OIDC provider can
be pointed at instead (`keycloakx.enabled: false`, then point `auth.*.issuer` at
that provider).

At startup the API discovers each configured realm's OIDC metadata in the
background, so the service never blocks on an unreachable issuer. Until discovery
succeeds a realm's verifier is `nil` and tokens for that realm are rejected `401`.
A realm that did not answer is asked again after 1, 2 and 4 seconds, then every 4
seconds for two minutes, then after 8 and 16 seconds and every 30 seconds from
there on (each wait up to a fifth shorter, so that replicas do not ask together).
A realm found starts the short waits again for the ones still missing, and is not
asked again itself. The log has one `oidc issuer discovery failed` line per realm
each time its error text changes, not one per try, and one `oidc realm discovered`
line per realm.
Each realm's discovery request has its own 10-second limit. The missing realms
(`main`, `admin`, `admin-api`) are tried together in one pass, bounded by the
configured realms, so a silent identity provider holds a pass for at most 10 seconds.
A pass waits for every result before it sleeps or publishes, no attempt for the same
realm overlaps the next pass, and cancelling the API context ends every in-flight
request. A realm found in the same pass restarts the short waits for the next one.
See `internal/oidc/oidc.go` (`DiscoverUntilFound`) and `pkg/auth/auth.go` (`SetRealms`).

Token validation enforces **issuer + signature + expiry**. The client-ID check is
intentionally relaxed (`SkipClientIDCheck`) because public-client tokens carry
`aud=account` rather than the app's client id; the authorized-party (`azp`) claim
is what gates the admin surfaces (see the Admin API gate below).

Validating a token **authenticates** the caller (populating a per-request
`RequestContext`) but does **not** create a platform `User` record. Handlers that
need the domain user look it up and fail if it has not been initialized.

### Realms and clients

The service knows three realm configs: `auth.main` (customer), `auth.admin`
(operator console) and `auth.admin-api` (machine Admin API), each an issuer URI +
client id (`internal/config/config.go`, `OAuth2Realm`). The realm names come from the
issuers, so they are whatever the deployment chose:

| Config | Who | Public client | Toolset / surface | Installer realm | Dev compose realm |
|--------|-----|---------------|-------------------|-----------------|-------------------|
| `auth.main` | Customers | `proxcloud-ui` | Customer API `/api/v1`, MCP client tools | `proxcloud` | `proxcloud` |
| `auth.admin` | Operators | `proxcloud-admin` | Admin console, MCP admin tools | `proxcloud-admin` | `proxcloud` |
| `auth.admin-api` | Machines | `proxcloud-admin-api` | Admin API `/admin-api/v1` | `proxcloud-admin` | `proxcloud` |

The installer (`keycloak.main_realm` / `admin_realm`) points `auth.admin` and
`auth.admin-api` at the same operator realm, distinguished by their client id. The
dev compose stack uses one realm for all three; there the MCP gate matches the admin
issuer first, except for project tokens, which always get the customer toolset.

**The customer realm must not be an operator realm.** An operator is whoever holds a
token of the operator realm; the client id in the token (`azp`) narrows that only as far
as the realm restricts who may use the client, and a customer realm with open sign-up
restricts nobody. With `auth.main` and `auth.admin` (or `auth.admin-api`) on one issuer,
every customer who signs up is a `SUPER_ADMIN` one login away. The API therefore refuses
to start when the customer issuer equals an operator issuer
(`config.Validate`, a trailing `/` ignored), with an error that names the three
variables. `PROXCLOUD_AUTH_ALLOW_SHARED_REALM=true` (`auth.allow-shared-realm` in the
config file) starts it anyway and logs a warning at every boot: it is for a development
machine, and the root `docker-compose.yml` sets it because that stack has one realm. No
installer, chart or production Compose file sets it.

### Accounts made by an operator

The operator console's **Create user** makes the login in the customer realm through the Keycloak
Admin API, with the `proxcloud-idp-admin` service account that per-organization SSO also uses, then
a platform user row keyed by the new account's id. The first login lands on that row. The response
carries a temporary password once; it is not stored, and Keycloak asks for a new one at first login.
The email counts as verified because the operator vouches for it. The console records that
confirmation from the first sign-in. An account that already holds the email is linked without a
password; linking it does not verify the address. **Delete user** removes the Keycloak account too, so the user
cannot log back in, removes the user from every organization and project
([Organization roles](#organization-roles-and-what-follows-them)) and ends
[everything that acts as them](#when-a-person-is-deleted-removed-or-disabled).

With no service account (`auth.sso.enabled: false`, or another OIDC provider) Create user answers
501: a row alone can never log in, so those users appear at their first login instead. The machine
Admin API's `POST /admin-api/v1/users` does the same without a `sub` (the temporary password is in the
response; no service account = 400), and with a `sub` stays a pre-create for integrators who manage the
IdP themselves. Its delete also removes the Keycloak account.

## Operator roles

Everybody who signs in to the operator realm (`auth.admin`) through its client is an operator. What they may do is decided
on every request by their row in the list of operators (`adminPermission`), which the console shows under
**System → Admin permissions**:

| The account | What it may do |
|---|---|
| has no row | Everything (`SUPER_ADMIN`). A new installation starts this way, so its first operator can set it up. |
| has a row | What the role of the row holds. |
| has a row with the role `REVOKED`, or with a custom role that no longer exists | Nothing: every operator route answers `403`. |
| has a row that cannot be read now | Nothing for the moment: `503`, "Your access could not be checked right now". |

The built-in roles are `SUPER_ADMIN`, `ADMIN`, `SUPPORT`, `BILLING_ADMIN` and `VIEWER` (`rolePermissions`,
`internal/platform/admin/admin.go`). A custom role is a named list of permission patterns such as `admin:tax:*`. Every
route below `/api/v1/admin` asks for one of these permissions, and so do the operator tools of `/mcp` and the job
triggers, which end at the same routes. `GET /api/v1/admin/me` answers the caller's role and permissions, and the audit log
keeps the role with the actor of each change and of each job they run.

**Give a role.** Name the person by the e-mail address or the ID of their account in the operator realm. The account does
not have to exist yet. An address is matched when they sign in, and from then on the row belongs to that account, also
after its address changes. Without `@`, enter the account ID, not a username or display name. Name one person at
a time: an entry with a space, a comma or a semicolon is refused (`400`). Use the ID if people can
change their own address in the realm. It takes `admin:permission:manage`, which also reads the list of roles to choose
from (`GET /api/v1/admin/admin-roles`).

Keep one grant per person. If the list has one for the account ID and one for the address, both stay and only one of them
applies. Revoke both to end the person's access.

A grant for an account ID shows the address of that account after its first sign-in, but it is not a grant to the
address. Another account with the same address uses its own grant. If it has none, it is refused (`403`), and its first
sign-in puts it in the list under its own ID with the role `REVOKED`, so that it does not hold everything. Give it a role
on that row. A grant to the address would not reach it and answers `400` with its ID. If the list shows no account
without access for the address, you can give the address a role before another account signs in with it. That does not
change the role of an account that is in the list by its ID.

**Limits.** An operator gives, changes and revokes only roles that hold no more than their own, and never their own row.
An account without a row holds everything, so only an operator who holds everything can put it in the list. The same goes
for a new Admin API key, because a key may do everything.

**Revoke, and remove somebody for good.** A revoke keeps the row and sets its role to `REVOKED`. It is not deleted, because
the account would then count as one without a row. A revoke does not touch the account itself or the Admin API keys the
person knows. When somebody leaves:

1. Disable or delete their account in the operator realm of the sign-in server.
2. Revoke their role in the console. The row then also covers a new account with the same address.
3. Delete the API keys they had, under **System → API keys**.

Whoever can make accounts in the operator realm can make an operator with every permission. Keep that right in the sign-in
server to the people who may have it, and give a new colleague their role before you make their account.

**Get back in.** If nobody is left who may manage operator roles, make a new account in the operator realm, with an address
that is not in the list, and sign in to the console with it. It has no row, so it holds everything and can correct the list.
Then give it a role, or delete it in the sign-in server.

With no operator issuer (`auth.admin.oauth2.issuer-uri` is empty) there is no operator realm: only an account with a row
is an operator. Deleting a user also removes their local operator grant, and a deleted account cannot be given a new
one. On sites with a separate operator realm, deleting a customer never removes an operator's grant, even if the account
IDs match.

## Credential schemes

```mermaid
flowchart TD
    req[Incoming request] --> limited{Project bearer?}
    limited -->|yes| scoped[Check digest, expiry, route, level and sign-in rules]
    scoped -->|in scope| handler
    limited -->|no| pub{Public path?}
    pub -->|yes| passthrough[Pass through; process token if present]
    pub -->|no| authz{Authorization header}
    authz -->|Bearer JWT| jwt[Verify against realm verifiers]
    authz -->|AWS4-HMAC-SHA256| sigv4[Verify SigV4 vs hmac_keys]
    authz -->|none / invalid| routed{Path served by a route?}
    routed -->|yes| unauth[401 empty body + WWW-Authenticate: Bearer]
    routed -->|no| notfound[404 envelope of the router mounted there]
    jwt -->|ok| rc[RequestContext: sub, email, issuer, azp]
    sigv4 -->|ok| rck[RequestContext: SigV4KeyID]
    rc --> handler[Handler]
    rck --> handler
```

### 1. OIDC JWT Bearer — `/api/v1` and `/admin-api/v1`

`Authorization: Bearer <jwt>`. The `Enforce` middleware
(`pkg/auth/auth.go`) tries each discovered realm verifier in turn; the first that
validates wins. Claims `sub`, `email`, `given_name`, `family_name`, `azp`, plus the
issuer, are copied into the `RequestContext` (`pkg/httpx/context.go`). A missing or
invalid token on a protected path returns `401` with an **empty body** and headers
`WWW-Authenticate: Bearer` and `X-Content-Type-Options: nosniff`. A path that no route of the
API serves, under any method, answers `404` in the envelope of the router mounted over it instead
(`not_found`; the Admin API's `NOT_FOUND` under `/admin-api/v1`), as it does with a valid credential: a client that probes for a document (`/.well-known/...`, `/register`)
is told it is not here, not asked to sign in. No handler runs for it. A path a route serves
under another method still answers `401` (`TestNoCredentialProtectedRoutesAnd404` walks every
route of the router without a credential).

### 2. AWS SigV4 — `/admin-api/v1` (machine-to-machine)

`Authorization: AWS4-HMAC-SHA256 Credential=<keyId>/<date>/<region>/<service>/aws4_request, SignedHeaders=..., Signature=...`

The verifier (`pkg/auth/sigv4.go`) parses the `Credential`, resolves `<keyId>`
against the `hmac_keys` table to its secret, checks `X-Amz-Date` is within a
5-minute skew and on the day of the credential scope, refuses a `SignedHeaders`
that leaves out `host` or `x-amz-date`, rebuilds the canonical request,
recomputes the signature through the standard SigV4 HMAC key-derivation chain,
and compares it constant-time. Region and
service are **not** pinned — they are read from the credential scope. On success the
`RequestContext` carries `SigV4KeyID`.

### 3. MCP authentication — `/mcp`

The MCP endpoint (`internal/platform/mcp/mcp.go`) accepts these credentials:

- **OIDC JWT** — already validated by `Enforce` (the path is on the public
  whitelist, but a valid bearer is still processed into the `RequestContext`). The
  MCP gate maps the token issuer to a toolset: `master` realm → admin tools,
  `clients` realm → client tools, anything else → `403`. MCP clients obtain the
  token through the standard MCP OAuth flow (see RFC 9728 discovery below). The
  `azp` binding is skipped on `/mcp` and on the tool calls it dispatches (see
  In-process tool dispatch), because an MCP client is its own OAuth client. What binds
  a customer's token to `/mcp` is its audience `proxcloud-mcp`
  ([Tokens issued for `/mcp`](#tokens-issued-for-mcp)).
- **Key** — `Authorization: Bearer <pk>.<sk>`, matching
  `^(pk[0-9a-f]{32})\.(sk[0-9a-f]{40})$`. A client personal access token is resolved
  by `Enforce` as its user (next section) and gets the **client** toolset. Otherwise
  the gate looks the pair up in `hmac_keys`, compares the `sk` constant-time against
  the stored secret, and a match grants the **admin** toolset.
- **Project token** — `Authorization: Bearer pct_…` on `POST /mcp` selects the customer tools. Each tool sends
  the same bearer through the API again. Listing a tool does not grant permission to use it.

Unauthenticated requests get an RFC 9728 challenge (below), which drives compliant
MCP clients into the OAuth flow.

## Client API tokens

A customer mints personal access tokens on the account page (`POST /api/v1/user/api-keys`
`{description, scope?, expiresInDays?}`). `Authorization: Bearer <pk>.<sk>` then acts as that user
(`pkg/auth/clientkey.go`). `scope` is `full` (the default, and what a token from before scopes means) or
`read`: a read token passes safe methods, the `POST /api/v1/project/{id}/resource` list route and
`POST /api/v1/project/{id}/registry/lifecycle/preview` (still rate limited), and answers
`401` on everything else: `/mcp`, because MCP tools can write, and the reads that return a live credential
(`s3-credentials`, `s3-keys`, `baremetal/{server}/iso` with its finish URL, and the `seed-kubeconfig` and
`platform-kubeconfig` of an installation). The payment confirm routes under `/api/v1/callbacks/` are `GET` but write, so they
refuse it with `401` too. A token past `expiresAt` answers `401`. The list route shows scope and expiry and
never the secret. A person has at most 50 valid tokens (`409` above); an expired or revoked one does not count.

The store keeps only a SHA-256 of the secret half; tokens from before that are converted at boot. A token cannot
mint another: `POST /user/api-keys` needs a signed-in session, so a token cannot outlive its own expiry.
Making and revoking one is in the person's security log (`GET /api/v1/account/audit`, resource type `API_KEY`).

## Project tokens

For a script that needs just one project, [make a project token](api.md#project-tokens) instead of a personal token.
Sign in, choose the project, then open **Organization → Members → Access tokens → New access token**. Choose the least access below and an expiry. The token is shown once; save it in a secret store. Send it as `Authorization: Bearer pct_…` to the API or `/mcp`. Give the MCP tool the project ID: the token cannot list projects. Seeing a tool in the list does not mean it can run it.

To rotate, create a replacement, switch the job to it, check **Last used** after a successful request and revoke the old token from the same page. Revocation takes effect on the next request, not work already in progress. Rotate credentials such as S3 keys and kubeconfigs separately if needed.

For a person's token, `rbac.Decide` intersects the maker's **current** rights with
one project and one level. The organization's sign-in rules apply as for a personal token. Removing the person from the
organization and inviting them back does not revive the old token: the new membership has a different ID. Removing them
from the project alone, or from the organization, also deletes the token (`401` from then on), so adding them to the project
again does not revive it either.

A [service account](api.md#project-service-accounts) belongs to the project, not to its maker. It cannot sign in.
Use **Organization → Members → Service accounts** to manage accounts and their expiring project access tokens.
The project API can also issue registry logins and sandbox API keys owned by the account. These credentials keep
working when the person who issued them leaves or the organization requires SSO. Project access tokens use the
account's level, limited by the token. The audit actor is `SERVICE_ACCOUNT` and `credential` is the token ID, never its secret.
Disabling an account revokes its credentials. Moving a project also disables its accounts (`disabledReason: project_moved`)
and revokes their credentials. Deleting a project removes both.
When either operation affects credentials, a `PROJECT_CREDENTIALS` event records the actor and counts in the same transaction.

With [workload identity](api.md#workload-identity), a pod or GitHub Actions workflow shows its identity token to get a
project token for the service account. The identity token must name the rule's audience and no other. For pods, the rule's
own cluster verifies the token (`TokenReview`, with the cluster CA pinned). For GitHub Actions, the portal verifies the
signature and matches the repository, branch, and event. It pins the repository ID on the first successful exchange.
The project token lasts one hour, has `source: workload` in `access_tokens`, and follows the service account's limits.
An API from before this feature refuses it. Each exchange's audit event names the account, rule, and pod or run.
The identity token is never stored or logged.

Managing these accounts needs `iam:manage`. Organization owners and admins and project owners hold it.
A custom role needs `iam:manage`, `iam:*` or `*`; `project:*` is not enough. SSO cannot grant a role that holds this permission.

| Level | What it can do in that project |
|---|---|
| `metrics` | Only `GET /api/v1/project/{id}/metrics` when [project metrics](api.md#project-metrics) are enabled. Requires `project:cloud_resource:read`. No resource lists or MCP tools. This is a token level, not a service account level. For Prometheus, issue it under a `read` service account so it survives a change of staff. |
| `read` | Read cloud resources, including the optional project scrape, `POST /api/v1/project/{id}/resource`, the public networks the project may use (`GET /api/v1/project/{id}/public-networks`) and the registry life cycle preview. No credentials or action calls, even those that only list data. `list_flavors` and `list_public_images` need at least `manage`. |
| `manage` | Also change resources and call actions. This includes sensitive operations such as getting a cluster's kubeconfig. |
| `full` | Also use `project:cloud_resource:api_access`, for example to read S3 credentials or connect a DNS zone. |

Even `full` cannot manage the project itself, see members or billing, use account SSH keys, reach an organization,
account or operator route, or issue another token (including console and download passes). A route that checks only
project visibility is closed to all token levels; the public network list checks visibility for a person and
`project:cloud_resource:read` for a token. Project tokens cannot list instance metadata options, which can include
settings for providers outside the project. Credentials used directly with another service, such as S3, have their own lifetime.

`pkg/auth/projecttoken.go` matches the route before passing the request to any handler. The project policy checks the
operation's permission again, including when a single route handles several actions. `access_tokens` holds the SHA-256
of the complete bearer, not a `client_api_keys` row. A server from before project tokens knows neither the `pct_` form
nor its table and refuses it rather than granting the rights of a personal token. Wait for all API replicas to upgrade before switching jobs. Before rolling back, stop those jobs or give them a credential the older version supports. Personal tokens keep their rights and expiry dates.

The operator controls the maximum expiry for **new** tokens with `PROXCLOUD_PROJECT_TOKEN_MAX_DAYS` (0–365, default 365). If an API caller omits expiry, it is 90 days or that maximum, whichever is shorter. Set `0` to stop creation without revoking existing tokens. Customers can still list and revoke their tokens.

## When a person is deleted, removed or disabled

A credential is judged at each use by whom it acts for, and nothing about that is cached between requests.

| Credential | Acts for | When its person is deleted |
|---|---|---|
| Personal access token (`client_api_keys`) | the person | deleted with the person; `401` |
| Project token of a person (`access_tokens`) | the person, in one project | deleted with the person; `401` |
| Sandbox API key of a member (`sandbox_api_keys`) | the member | deleted with the person; `401` |
| Registry token of a member (`registry_tokens`) | the member | deleted with the person; `401`. A pass the registry already holds lasts up to 5 minutes |
| Session token from the identity provider | the person | `401`. The API keeps the deleted `sub` (table `deletedUsers`), so a token that has not expired does not make the person again |
| Vault session of a person | the person's current rights in the project | refused as soon as deletion starts, even while memberships still exist |
| GitHub connection of a project | the current rights of the manager who connected it | stops; another manager connects again |
| Service accounts, their tokens, keys and registry logins, Vault application logins, a cluster's pull token | the project | stay, whoever made them |

S3 keys, kubeconfigs, database passwords and other access to the project's resources belong to the project too. If the
person knew them, rotate them, and the credentials of service accounts they issued.

The credentials, the memberships and the user row go in one transaction, after the identity provider has removed the
login. The row is marked first (`deletingAt`), and from then on nothing acts as the person. If the delete stops, the
console shows that it is not finished; delete the user again to finish it. Someone who signs up again with the same
address gets a new `sub` and starts with nothing. Without an identity service account the login stays at your provider,
and a person who was deleted cannot come back under the same `sub` until you create the user again with
`POST /admin-api/v1/users` and that `sub`.

At every start the API also ends the credentials of people who were deleted before v0.20.0. Before that version, somebody
whose session had not expired could use the portal again right after the delete. They then have a user row again and keep
the keys they made since. They look like everybody else, so the API does not end these: look through the user list after the
upgrade, and delete again whoever should not be there.

**Removed from an organization or project.** A personal access token keeps working for what the person may still do, and
no more, from the next request. Project tokens, sandbox keys and registry tokens of a project they can no longer use are
refused.

**Disabled account or new password in the identity provider.** Both change how the person signs in, and nothing else. A
disabled person's session ends when its access token does, but **their keys and tokens keep working**, and a password
reset does not end them either: the API does not ask the identity provider about them. To end them, disable the account
there if the person must not make new keys, then open the user in the operator console and choose **End all keys**
(`DELETE /api/v1/admin/user/{id}/credentials`, `admin:user:update`). Service accounts are not touched.

## Sign-in methods on the account page

The account page lists the identity-provider links Keycloak holds for the account (`GET /api/v1/account/sign-in-methods`):
provider alias, the account's name at that provider, and when it was added. The API reads them with the SSO service
account (`proxcloud-idp-admin`, Admin API `federated-identity`); without that account configured the route answers
`501`. A method is known by the provider and the provider's fixed id, never by the email address.

The API keeps the links it last saw per account (table `accountSignInMethods`). The first read only records them. A link
that was not there at the previous read is answered with `attachedAt` and writes a `CREATE` `SIGN_IN_METHOD` line in the
person's security log, once; the line is written in the same transaction as the record, so a link is never taken as
known without its line (if the line cannot be written, the read fails and the next one tries again). The page shows a
notice for such a link for 30 days. The read runs on the account page and at each sign-in to the console (`POST /api/v1/user`, posted once per Keycloak session, and again when the address is confirmed within it), so the line of a link attached
during a sign-in is written at that sign-in. A removed link is forgotten, and attached again it counts as new. The page
only shows the methods: removing one is not offered yet.

## Sandbox API keys (E2B)

The E2B-compatible API under `/e2b/` (see [e2b-compat.md](e2b-compat.md)) is outside
`Enforce` (public prefix) and takes a sandbox API key in `X-API-Key` or `Authorization: Bearer <key>`
(`internal/platform/project/e2b.go`, `e2bAuth`). The `sandbox_api_keys` table keeps only its SHA-256.
A key works in one project and on one [sandbox provider](managed-sandbox.md#51-keys). Keys made under
**Sandboxes → API keys** act for the member who made them and stop when that member loses cloud-resource management
rights or has to use organization SSO (`403 sso_required`). If the sign-in rules cannot be checked, the API returns `503`.
Keys issued to a [service account](api.md#project-service-accounts) use that account's level instead. An account
with `read` can list sandboxes but cannot start or change them or get credentials for running commands.

## Container registry logins

The registry asks for a pass on every pull and push. The portal is its token service
(`internal/platform/project/registry_tokens.go`, `GET /api/v1/internal/registry/token`, a public path): the client sends
its login in the Basic header, and the login is the only proof, whoever passes it on. A registry exists where the operator
has switched it on ([managed-services.md](managed-services.md#container-registry)). The build-attempt login is not in use yet:

| Login | Who | May |
|---|---|---|
| A `pcr_` token as the password, any user name | Made by a member (`POST /api/v1/project/{id}/registry/tokens`) | Pull in its project, and push when it was made with `push`. New tokens are bound to the registry selected at issue; older tokens without a registry ID still work on registries attached to the project |
| A `pcr_` token owned by a [service account](api.md#project-service-accounts) | A job, not the member who issued it | Pull from the selected registry; pushing requires `push` and an account with `manage` or `full` |
| The same token format, written by the portal into a Secret of a customer's cluster (`POST /api/v1/project/{id}/registry/cluster-access`, `registry_cluster.go`) | The nodes of that cluster | Pull in its project, as long as the project has the cluster. It hangs on no member. Whoever may read Secrets in the namespace has it |
| User `cluster.<provider id>.<cluster external id>`, a pod-bound Kubernetes ServiceAccount token as password | A pod in a managed cluster | Pull from its own project's registry only if `registry_attachments` covers the cluster and namespace. No attachment is created by the pull Secret route |
| The same `pcr_` token format, made by the platform for one build attempt (`IssueRegistryToken`) | A function's build (nothing asks for one yet) | Pull and push one repository. The pass names the one tag its image is meant for; the registry does not hold that by itself. It ends with the attempt |
| User `fn.<function id>`, a password derived from the provider's pull key (`secret.pullKey`) | The machines that start a function of an image of its project's registry (a pull Secret of that function, [managed-functions.md](managed-functions.md#images-of-the-projects-own-registry)) | Pull in its project, as long as the function's record exists |

Each member and service account can hold up to 50 live registry tokens per project, including tokens with no
expiry. At the limit, revoke an unused token before issuing another. Existing tokens still work; builds and
managed cluster logins do not count toward the limit.

For cluster identity, the portal looks up the cluster by provider and external ID. It checks the RS256 signature
against Kamaji's `sa.pub` on the management cluster, the issuer `https://kubernetes.default.svc.cluster.local`,
the sole audience `registry.proxcloud.io`, the times and the ServiceAccount and pod claims. The key is cached for
up to ten minutes. A failed signature can trigger a new read once a minute. An unreadable key gives 503, never a pass.
There is no call to the tenant API: deleting a pod alone does not invalidate its token before expiry. Removing an
attachment stops new passes immediately. A long pull may need another exchange or a kubelet retry.

A member's token acts as that member: for every pass the member must still have `project:cloud_resource:api_access` in
the project, as when the token was made. The [guard of organization SSO](#per-organization-sso-guard) judges it as an API token of that
member (`GuardToken`): where the organization requires SSO of him the pass is refused with `sso_required`, and the token is deleted with his API
tokens, in the transaction that turns the rule on. Other logins do not use member sign-in rules. Disabling or deleting a service
account revokes its login; a registry pass already issued can last up to five minutes. Nothing counts the attempts. The logins
hold at least 160 bits, one of the wrong shape is refused before anything is read, and one address often stands for many innocent
clients.

The pass is a JWT signed with the provider's Ed25519 key (`secret.signingKey`, `alg: EdDSA`). It names `proxcloud` as its
issuer and the registry's host as its audience, and holds for 5 minutes from the moment the login is read, or until its
login ends if that is sooner. So **a revoked token or a lost right still counts for up to 5 minutes**, and a transfer
that has begun is not cut. `iat` is a minute in the past, because the registry refuses a pass from its future and its clock is another one. Besides `access`,
which the registry reads, the claim `proxcloud` holds `project`, `kind` (`user`, `service_account`, `cluster`, `build`, `function`),
`quotaBytes` (what the project may store) and, for a build, `tag`.

The portal signs passes of the kind `portal` for itself (`registry.go` in the same package): to list the repositories, to
read and delete tags for a member with the right to do so, to put a tag on the image of a function's deployment and take
it away again, and to read what each project has stored and how full the registry's volume is. No login ever gets one.
Each names one repository, or the list of all, whose answer is cut to the member's project before it leaves the portal.

## Access grants

When an operator enables **Access grants** in **System → Configuration**, member managers can
[give access](api.md#access-grants) to an organization member or group for one server, one project
or every project in the organization, including future projects. To give someone only the access you
choose, invite them as `Basic` first. A grant adds rights; it never limits rights from a role
or another grant.

| Level | Cloud resource permissions |
|---|---|
| Viewer (`read`) | Read resources. |
| Editor (`manage`) | Viewer plus creating, changing and deleting resources. |
| Full access (`full`) | Editor plus API access, including operations that return credentials. |
| Operator (`operate`) | One server only: view, start, stop and restart. |

For [one Proxmox server](api.md#shared-servers), choose Viewer or Operator. Both see
its name, status, addresses, size and the project and organization names under **Servers
shared with you**. Neither grant opens the project, console, credentials, metrics or volumes.
Giving Operator access requires read and manage permissions. In a suspended project an
Operator can stop the server but cannot start or restart it. Deleting the server ends the
grant, even if a new server gets the same name or number.

Even Full access does not give control of members, roles, project settings, billing, Vault,
service accounts or tokens. A grant never authorizes a project token, a personal sandbox key
or a personal registry login. Use a personal API token for requests based on a grant.

To give access, you must manage members at that scope and hold the level's permissions
**without** grants. Only organization owners and admins can give organization-wide access.
You cannot grant access to yourself or to a group you belong to. To revoke a grant, you need
only the corresponding member-management permission. Removing a project membership does not
revoke a separate grant. Review grants and group memberships when reducing someone's role.

An optional end time stops the grant from counting on the next request at or after that time.
**S3 keys, kubeconfigs and database passwords already obtained keep working.** Rotate or
revoke them separately. Expired grants remain in the list until removed. Turning off new
grants leaves existing access, listing and removal in place. Leaving the organization ends
both direct grants and group membership; rejoining does not restore them.

## Organization roles and what follows them

Tenant authorization is per organization: a member holds one role there, built-in
(`OWNER`, `ADMIN`, `MEMBER`, `Basic`; `internal/platform/rbac/roles.go`) or custom (a named set of
permission patterns, `roleDefinition`). `org.Policy` reads it on every request. A
project adds one thing: a project membership `{sub, role}` with role `OWNER` or `MEMBER`,
where a project `OWNER` holds ADMIN-level permissions on that project whatever their
organization role (`project.Policy`).

Whether a person sees one organization or project, and whether their role holds a permission
there, is answered by one pure function, `rbac.Decide` (`internal/platform/rbac/decide.go`):
`org.Policy`, `project.Policy` and `project.Service.CanAccess` read the facts (membership, role,
what the role grants, the entry in the project and any token limits) and ask it. Three rules stand outside it: the
list of projects (`project.Service.ListForSub`) selects by the same rule of who sees a project in
its query, nobody gives a role with more than their own (`rbac.Covers`), and `org.Service` lets
only an `OWNER` delete an organization, whatever a custom role holds. So `organization:delete` is
not among the permissions a custom role can be given (`rbac.OwnerOnly`); a role that got it before
v0.20.0 keeps it without effect, as `*` and `organization:*` do. Nothing is cached: a right that is taken away is gone at the next request, and an open event stream or server console ends within seconds. Two things
follow:

- **A refusal says what is missing.** The `403` carries the permission, the place and the caller's
  own role in `errors.details` ([api.md](api.md#a-missing-permission)). It never says
  who holds a role, and somebody who may not see a project learns nothing about it, not even that
  it belongs to an organization of theirs.
- **"Could not look" is not "no".** When the account, the membership, the role or the project
  cannot be read, the answer is `503`, also for a sandbox API key, a member's access token of the
  container registry, the event stream, the acceptance of an invitation and an operator whose row
  of the operator list cannot be read, and no list or menu is shown as if the person held nothing.
  The SSO rules answer `sso_unavailable` for a break-glass owner whose membership cannot be read.
  A personal API token is looked up one step earlier, when the caller is identified: one that
  cannot be read is still a `401`.

These rules keep the organization and the project role in step
(`internal/platform/org/membership.go`, `policy.go`):

- **A person's project role counts only inside the project's organization.** Reaching a project as a person
  (`project.Service.CanAccess`) and every project permission (`project.Policy`) require
  a current membership of the project's organization, for an explicit project member
  and a project `OWNER` too. A project with no organization is reached by its members.
  A project permission in a custom role counts only in projects the person belongs to.
  Only `OWNER` and `ADMIN` roles give visibility of every project. An access grant in
  another project gives only the permissions of the grant, not those of the role.
  So a project membership is given to members of the organization only:
  `POST /project/{id}/members`, the operator's `POST /admin/projects/manage` and the
  `userIds` of the operator's project create (`POST /admin/project`) answer `400` for
  anybody else.
- **Leaving the organization leaves its projects.** Removing a member
  (`DELETE /organizations/{id}/member/{sub}`, and the operator and Admin API removals)
  deletes their memberships of the organization's projects in the same transaction, and
  the project tokens, sandbox keys and registry tokens that act as them there
  (`org.Repo.EndProjectCredentials`). The pending invitations of their proven address to the
  organization and to its projects go too: a new one brings them back. An accept reads its
  invitation and its sender's right again under the organization's member lock, so a removal or a
  revoke that came first wins. Removing them from one project, also by the operator,
  or moving the project to an organization they are not in, does so for that project. A
  token left from before v0.20.0 is deleted when its person is added again, so it does
  not come back to life. What a service account, a cluster or a build holds stays.
  Removing someone who is no longer a member is allowed and clears what an earlier
  removal left. Adding a member starts from no project memberships: one left from an
  earlier time in the organization is dropped before the projects asked for are given,
  on the customer console and on the operator's add (`POST /admin/organizations/{id}/member`,
  which gives no project).
- **A project that moves follows its new organization.** The customer's move and the operator's
  (`PUT /admin/project/{id}`) drop the memberships of people who are not in the new organization, with
  the credentials above, and leave project `OWNER` only to an `OWNER` or `ADMIN` of it; anybody else
  becomes a `MEMBER`. An operator becomes no member of the project.
- **Each change is in the audit log.** Adding or removing a member, changing a role,
  sending, accepting, declining or revoking an invitation, for an organization or a
  project, writes an event with the actor and, in `resourceMetadata`, the person
  (`member.sub`, `member.email` or `invitedEmail`), `oldRole` and `newRole`. A custom
  role's change and a project's move have the old and new values in `changes`. The
  organization reads them at `GET /organizations/{id}/audit`. A change by an operator is in
  the operator's audit log, as `ADD_MEMBER`, `REMOVE_MEMBER`, `CHANGE_ROLE` or `INVITE`, with
  `member.<sub>` or the invited people in `changes`; the organization sees only that an
  operator sent a project invitation.
- **A demotion resets project `OWNER`.** A role change that takes permissions away turns
  the member's project `OWNER` memberships in that organization into `MEMBER`, in the
  same transaction. The membership does not record whether `OWNER` came from the
  organization role at project creation (org `OWNER`/`ADMIN` become project `OWNER`) or
  from an explicit grant, and an admin can grant themselves project `OWNER` anywhere, so
  an explicit grant is reset as well; an owner or admin grants it again where wanted.
  Taking permissions out of a custom role, or deleting the role, does the same to every
  member who holds it, also when an operator does it.
- **A new custom role starts with no holder.** Members and invitations name their role. Deleting a
  role leaves its name on them, where it grants nothing, so a new role cannot take a name that a
  member or a pending invitation still has: `400` on the customer's and the operator's create
  (`org.Repo.RequireFreeRoleName`). Give those members another role and revoke those invitations first.
- **`OWNER` belongs to owners.** Only an `OWNER` grants the `OWNER` role, changes the
  role of an `OWNER`, or removes one. An organization keeps at least one `OWNER`: the
  last one can be neither removed nor demoted, on every path (`400`; the Admin API
  answers `409`).
- **`ADMIN` comes from who sees every project.** An `ADMIN` sees every project of the
  organization, which no permission of a custom role gives. So only an `OWNER` or `ADMIN`
  grants the `ADMIN` role, by an invitation or a change of role, also when a custom role
  holds the same permissions.
- **Deleting a user leaves every organization and project.** The operator console's and
  the Admin API's user delete remove the user's memberships through the write the customer
  console's and the Admin API's member removal use, with the user row in one transaction,
  and refuse an organization's only owner. The same transaction ends the user's
  [keys and tokens](#when-a-person-is-deleted-removed-or-disabled). A refusal changes nothing, except when the user
  became an organization's only owner while the delete ran: then the login is already
  gone; give the organization another owner and send the delete again. The ways past a
  refusal:
  [reference/users.md](../web/admin/src/docs/content/reference/users.md#delete-admin-apiv1usersid).
- **Nobody hands out more than they hold.** Besides `organization:manage_roles`,
  granting a role other than `MEMBER` or `Basic`, changing or removing a member who holds one, and
  creating, editing or deleting a custom role require that the role's permissions are
  all within the caller's own (`rbac.Covers`, compared on what the patterns expand to).
  Custom role writes check the caller's current rights against both the existing and requested
  permissions under the same lock as membership changes. A demotion that finishes first counts.
  `MEMBER` and `Basic` are ordinary roles every member manager (`organization:manage_members`) may give
  and take. `ADMIN` and `*` gained `iam:manage`, and `ADMIN` `organization:audit` and the Vault permissions. A
  manager who covers their previous permissions can still revoke them, including pending
  invitations, but needs the new permissions to grant them.
- **The project role `OWNER` takes all that it holds.** `project:manage_members` adds and
  removes a project `MEMBER`. Giving somebody the project role `OWNER`, changing it or
  removing its holder also requires that the caller holds on that project everything a
  project `OWNER` holds (`project.Policy.OwnerCheck`): a project `OWNER`, an `OWNER` or
  `ADMIN` of the organization, or a custom role with the same permissions. Anybody else
  gets `403` with the first permission that is missing. The rule is decided on the
  project as it is stored when the change is written. A project has the roles `OWNER` and
  `MEMBER` only: adding a member without a role gives `MEMBER`, any other name is `400`.
- **A project `OWNER` who left can be removed.** `DELETE /project/{id}/members` refuses
  to remove a project `OWNER`, except one who is no longer in the project's organization.
- **The organization's audit log needs `organization:audit`.** `GET /organizations/{id}/audit`
  and its `/export` are for `OWNER`, `ADMIN` and a custom role with that permission. A
  `MEMBER` gets `403`: the log names people, projects and resources they may not see.
- **Moving a project is an organization decision.** `PUT /project/{id}/organization`
  needs `project:update` and `project:delete` at the organization level in the source
  organization (a project `OWNER` role does not count) and `project:create` in the
  target. After the move only members of the target organization stay on the project; a
  project `OWNER` stays one only as the mover or as an `OWNER`/`ADMIN` of the target.

The cloud read routes of a project (`POST /project/{id}/resource`,
`GET /project/{id}/cloud/{resourceId}`, the catalog actions of
`POST /project/{id}/cloud/action`, `/init/{projectId}`, `/search/{projectId}`,
`cost-info`, `quota-usage`, `resources/counts`, `resource/count`, `resource-types`,
`gpu-capacity`, `instance-metadata-options`) require `project:cloud_resource:read`, not
membership alone; `MEMBER`, `ADMIN`, `OWNER` and a project `OWNER` all hold it. In
`cost-info` the balance, credits, amounts owed and bill-derived costs need `billing_profile:read`
and are left out without it, never sent as zero. In search, bills need
`billing_profile:read_invoices`. Where another organization owns the paying profile, both are asked in that
organization: without them `cost-info` still shows the project's own costs, and nothing of the profile's.
The project's billing summary and the `unpaidBills` count ask there too: without `billing_profile:read` the summary
is the profile's `id`, `status` and `currency`, and without `billing_profile:read_invoices` the count is `0`.
The list of a project's providers (`GET /project/{id}/service`, one of them by id, and its locations) is open to
everyone who can open the project: the console builds its menus from it. The member list of a project needs
`project:cloud_resource:read` or `project:manage_members`.
Redeeming a promotion code needs `billing_profile:update` on the profile's organization.

**Basic membership.** When access grants are enabled, an organization can invite or assign people as `Basic`. The role itself grants no permissions. A `Basic` member can see their organization's summary and leave it, but cannot read its member list or billing profile. Invitations and SSO do not add `Basic` members to projects. New projects only include a `Basic` member if explicitly named or if they are the creator. Billing activation keeps existing project memberships for `Basic` members without adding new ones. Turning grants off does not change existing memberships. `BASIC` is a separate, valid custom role name.

### Groups

An organization can put its members into named groups, so that a grant given to a group reaches everybody in it from their
next request on. This needs access grants to be switched on (operator console, Configuration).

- Holders of `organization:manage_members` make, rename and delete groups and choose their people. Everybody with
  `organization:read` sees the names and how many people and grants each has, not who or where.
- Adding a person gives them all the group has. So the caller must hold the right to give every grant of the group that
  has not ended, at its own place: otherwise the manager of one project could let somebody into another. Nobody adds
  themselves. Taking a person out needs no more than `organization:manage_members`.
- Somebody who leaves the organization is out of its groups, and comes back to none. **A change of role does not touch
  groups**: an admin who becomes a `MEMBER` stays in theirs with all they give. Check their groups when you take a role away.
- Deleting a group ends the access it gave. Its people stay in the organization.
- With the switch off nobody makes or renames a group or adds a person. What groups give goes on, and people and groups
  can still be removed.
- At most 50 groups in an organization and 200 people in a manually managed group. Groups do not contain groups.

A group can instead be filled by the organization's SSO provider. To set its `idpGroup`, enter the exact name or ID
from the provider's groups claim. The caller must be able to give every live grant of the group, including when they
submit the same mapping again. Setting, changing or clearing a mapping removes existing group members. A mapped
group cannot be edited by adding or removing individual members.

Only sign-ins through the organization's own active provider synchronize its groups, for both existing and newly
provisioned members. The groups must come from that same provider, even if Keycloak refreshes a session after another
provider signed in to the account. Group membership lapses seven days after the most recent authentication
(`auth_time`), even for personal API tokens. Refreshing an access token does not extend that window. Older token claims
cannot undo a newer synchronization. Without `auth_time` or matching groups from the provider, the sign-in still works
but groups are not synchronized. Switching off access grants prevents new group members but still applies departures.
Remove people at the provider so they do not regain access on their next sign-in.

Changing the groups claim, enabling the provider, admitting guests or more of them (`guestAccess`), or verifying a new
domain requires the right to give every live grant of every mapped group, even with auto-provisioning off. Deleting the provider removes its mappings and their
members. A replacement provider does not fill those groups until they are mapped again.

**What a `MEMBER` reads of billing.** The built-in `MEMBER` role holds `billing_profile:read`,
`read_invoices`, `download_invoices` and `read_transactions`, and none of the patterns that change
something: `update`, `add_funds`, `manage_payment_methods`, `create`, `delete`
(`internal/platform/rbac/roles.go`; `TestFinancialMutationPermsRestrictMember` holds `read` and the
absence of `update`, `add_funds` and `manage_payment_methods`).
The permission is the organization's, not a project's, and so is the billing profile: a `MEMBER`
reads the organization's profile, its balance, its bills and its payment history, also where a
bill covers a project they are not a member of, and changes none of it. That is one profile
paying for one organization, the normal case. Where an operator has set a profile to pay for a
second organization as well, or has moved the owner organization to another profile, every route
of the profile still asks only the profile's own organization (its `organizationId`;
`GetOrganizationForBillingProfile`): its bills and transactions, its `cost-info`, credits, cards,
bank transfers, savings and every change of it answer a member of the owner organization under
the role held there. Only the read of the profile itself needs no billing permission: it answers any member of its owning organization except `Basic`. A person who
is a member only of another organization that pays with the profile gets the profile's `404`,
whatever their role. The profile list (`GET /billing-profile`) shows the profiles that the
caller's organizations pay with now, each where the caller holds `billing_profile:read` in its
owner: a profile its owner no longer pays with is not listed to the owner's members, who still
open it by its id. The bills cover the projects of both organizations. An organization that
wants members without those reads gives them a custom role without the `billing_profile:*`
patterns: the organization's billing routes that read a profile's bills, transactions, cards,
credits or savings then refuse them (`403`), and the profile list (`GET /billing-profile`)
answers empty. Project `cost-info` leaves out the balance, credits, amounts owed and costs;
search returns no bill. Four reads stay open under such a role. The read of one profile
(`GET /billing-profile/{billingProfileId}`) asks only that the caller is a member of the
organization that owns the profile, so it answers the profile's summary with its balance and
credits to every member of the organization except `Basic`. The project's billing summary
(`GET /project/{id}/billing`, the MCP tool `get_project_billing`) asks only that the caller can
open the project, so it answers the paying profile and its balance to every member of the project,
except `Basic`, if the project's own organization owns that profile. The project's resource statistics (`GET /project/{id}/resource/count`) ask
only for `project:cloud_resource:read`, and their `unpaidBills` field is the number of `SENT`
bills of the paying profile: such a member reads how many bills are unpaid, not the bills, again only of a profile of the project's own organization. And a
project `OWNER` holds ADMIN-level permissions on that project, so `cost-info` and search there
still show them the balance and the bills of the profile that pays for it, if the project's own organization owns that profile.

Joining an organization takes the person's consent (`internal/platform/org/invite.go`).
`POST /organizations/{id}/member` stores an invitation bound to the email address, with the
role and projects asked for, and answers the same whether or not an account has the address.
It needs what giving the role needs (`organization:manage_members`, and for any role but
`MEMBER` or `Basic`, `organization:manage_roles` and a role within the caller's own), checked again for
the sender when the invitation is accepted. The sender puts people only into projects that
they can see (`org.Policy.VisibleProjectIDs`): a listed project that they cannot see answers
`400` as one that does not exist, and no list means the projects they see when they send it.
An `OWNER` or `ADMIN` sees them all. At accept a project that the sender no longer sees is
left out and the others are joined; with none left the person joins the organization alone. A `Basic` invitation never adds the recipient to projects.
Only an account whose address the identity
provider has verified as the invited one sees and accepts it, within 7 days. Holders of
`organization:manage_members` list the pending ones and revoke one (`GET` and `DELETE
/organizations/{id}/invites`); revoking an invitation takes what removing a member with its
role takes, and a revoked token admits nobody: an accept reads the invitation again under the
organization's member lock, which a revoke takes too, and writes the membership and the end of the
invitation together. A new invitation replaces the pending one of the same address, which takes the
right to revoke that one (`403` otherwise). Somebody who becomes a member another way uses the
organization's invitations of their address up. The operator
console's and the Admin API's member add still add an account directly. Members added
without consent before this remain, so what an organization can do to a member is still
bounded by the SSO rule below.

**Invitation binding** (organization and project invitations alike, `user.MayTakeInvitation`):

- The token in the link admits nobody by itself. It finds the invitation, and the account
  that uses it must hold the invited address as its proven one (`emailConfirmedAt`, from the
  identity provider's `email_verified`). Both addresses pass through one function,
  `user.NormalEmail`: ASCII white space trimmed, ASCII letters in lower case, every other
  byte as it is. No dot or plus rewriting and no Unicode case folding, so `Kate@Example.com`
  reaches `kate@example.com` while a look-alike (a Kelvin sign for the `K`, a Cyrillic `а`, a
  trailing no-break space) or another case of a non-ASCII letter does not.
- The token that the identity provider issued last decides about the address and its confirmation
  (`users.emailClaimAt`), in whatever order tokens arrive. One from before the confirmation cannot undo it, and a
  newer one that reports the address as unverified clears it. Of two tokens of one second the unverified one decides.
  An account confirmed before this field existed counts from the time of its confirmation. The organization and
  invitation routes apply the token of the request itself first, so a newer unverified one accepts nothing.
- The project invitation form rejects an existing member's address even before confirmation. This check only
  avoids a duplicate. A different account that has proved it owns the address takes precedence.
- An account that has not proven the invited address, or holds another one, gets `403`. When
  the account's own address is another one, the answer names the invited one masked (`k***@example.com`) with
  `errors.details.reason` `other_address`, and the console asks for another account, also before the address is
  confirmed. The address compared is the one that the identity provider reports for the account, never one that the
  request names. The answer does not tell whether another account exists. The person proves the address
  by a mail of Keycloak: the console's invitation page and start page offer **Confirm email address**,
  a sign-in with `kc_action=VERIFY_EMAIL`. Keycloak shows its page, sends the mail, and the link comes
  back to the invitation with a token whose `email_verified` is true. ProxCloud sends nothing and holds
  no token of its own for it. The button shows when `GET /api/v1/account/details` answers
  `canConfirmEmail`: the address is not proven, the customer realm has a mail server, and the session
  came with the account's own password (not through a provider, and the account is not bound to an
  organization's). That decides the button only: Keycloak runs the action for any session that asks for
  it, and the click in the mailbox is the proof. A password reset by mail does not prove the address in
  Keycloak 26.8.4, with its own reset flow or ProxCloud's. An account looks up at
  most 30 invitation tokens a minute (get, accept, decline, per kind and per API replica), then
  `429`.
- One account sends at most 20 invitations a minute and 10 an hour to one address, per kind and per
  API replica (`org.InviteLimiter`), then `429`: nothing is stored and no mail goes out. Invitations
  from the operator console do not count.
- The membership is on the account's `sub`, so it holds for every sign-in method linked later.
  The accept records how the account signed in, in the audit event (`signInMethod`,
  `invitedBy`) and on the new organization membership (`joined`: kind, method, sender, time),
  which the member list answers: the alias of the provider (`google`, `org-…`), `local` for the
  account's own password, `token` for a personal access token.
- A project invitation is checked again for its sender at accept, as an organization one is:
  `project:manage_members` on a project that the sender can see, and in an organization that requires SSO
  (`enforceSso`) `organization:manage_members` for an address outside its verified domains,
  the rule that also applies when it is sent. Without that right a project owner cannot bring
  an employee's private address into such an organization. An invitation from the operator
  console (`invitedByOperator`) is the operator's: it records no sender (no `invitedBy` on the
  invitation, the membership or the audit event) and is not checked again.
- Accepting a project invitation adds the organization membership and the project membership
  in one transaction: a project that refuses the join (suspended) leaves no organization
  membership behind.
- A first sign-in joins nothing: membership comes from an accepted invitation, the operator, or
  the organization's own provider (JIT, below).

**Customer rows only for the customer realm.** The API makes and reads a customer's user row
(`user.Repo.Require`, `POST /user`) only for a token of `auth.main`'s issuer
(`user.Repo.SetIssuers`). A token of the operator realm on a customer route is refused
(`403`), so an operator's address never becomes a second proven row next to the customer's own
(`FindVerifiedByEmail` takes the first). A row an earlier version made that way is no longer
reached through the operator's token.

## Per-organization SSO guard

With SSO on, a guard (`internal/platform/sso/guard.go`, installed with
`authn.SetGuard`) gets the last word on every authenticated `auth.main` request,
public paths included. A refused request on a protected path answers `403` with a
code (`sso_required`, `sso_idp_disabled`, `sso_domain_not_allowed`,
`sso_idp_mismatch`, `sso_guest_not_proven`, `sso_guest_not_invited`, `sso_guest_has_account`,
`sso_operator_refused`, `sso_scope_missing`, `sso_unavailable`);
on a public path the caller is treated as anonymous. Operators in their own realm and
hmac keys are out of its scope.

An organization's **enforcement** (`enforceSso`) applies to a person when the
organization's IdP provisioned their account (`users.ssoAlias` is its alias) or their
email is in one of the organization's verified domains (`covered` in `guard.go`). Being
a member is not enough: members were added by email without consent before invitations, and
an operator still adds directly, so enforcement by
membership would let any organization lock a stranger out of every organization they
belong to. The same test decides whose API and registry tokens are deleted when enforcement turns on
and when a member is removed from an enforcing organization, on the customer console, by an operator or through
the Admin API. A member with an outside
address who never signed in through the IdP therefore keeps password sign-in and their
tokens; an organization that wants every member behind its IdP gives them addresses in
a verified domain or has them sign in through the IdP once.

**Claims of Microsoft Entra.** When the OIDC provider of an organization has guest access
(`guestAccess` in its row) and its issuer is one Entra tenant
(`https://login.microsoftonline.com/<GUID>/v2.0`, `entraTenant` in `entra.go`), ProxCloud adds five
mappers to the provider in Keycloak. At every sign-in they copy claims of the ID token to user
attributes that only an administrator sees and edits, and the scope `proxcloud-sso` puts these in
the access token, not in the ID token or UserInfo. A claim that is missing at a later sign-in empties
its attribute, and an empty attribute gives no claim. Other providers get no such mapper.

| Claim of the access token | From the ID token | Says |
|---|---|---|
| `entra_tid` | `tid` | the tenant the person signed in to |
| `entra_oid` | `oid` | the person's object in that tenant |
| `entra_idp` | `idp` | the tenant the account lives in, as an issuer URL; normally missing for the tenant's own people |
| `entra_email` | `email` | the address in the ID token; `email` itself may come from UserInfo |
| `entra_edov` | `xms_edov` | whether the home tenant owns the domain of that address (an optional claim of the app registration) |

The API reads them into `RequestContext.Entra` (`httpx.NewEntraClaims`): IDs only when they are
GUIDs, and no home tenant for personal accounts or an account that is not in Entra.

**First guest sign-in.** Guest access is off by default. Use the OIDC discovery URL for your
own Microsoft Entra tenant, not `common` or `organizations`. In the app registration's token
configuration, add `email` and `xms_edov` to the ID token. In the organization's single sign-on
settings choose whether to admit only invited B2B guests (`invited`) or all B2B guests of that
tenant (`all`). Neither setting requires Trust Email or changes the rules for a verified
address in the organization's own domain.

For a new guest, the guard checks the tenant against the issuer, requires a guest object ID
and a different work or school home tenant, and checks that `xms_edov` is true and the ID
token address matches the session address. It reads the current provider, retirement status
and domain ownership before allowing the account to be created. A reserved domain or a domain
verified by **any** organization is excluded. A guest's address never counts as globally verified.

- `sso_guest_not_proven`: missing or invalid proof. The organization's `sso.login_refused` audit
  event gives `detail`: `tenant`, `object`, `home` or `address`, once an hour per reason and
  person on each API replica. For `address`, check both optional claims and the address in UserInfo.
- `sso_guest_not_invited`: `invited` requires an unexpired invitation from this organization to
  that address. A project invitation alone does not qualify. Accept the invitation to join.
- `sso_guest_has_account`: the person already has a local account. Sign in as before and ask
  for an invitation to that account. An existing account cannot be converted to a guest.

Later sign-ins must match the original organization, tenant, object and home tenant, even if the
address has changed to one in the organization's own domain. Neither a new invitation nor the
address proof is required again. Another organization's enforcement for the current address still
applies (`sso_required`). Managed Vault rechecks the Entra identity of console sessions; its own
sign-in page cannot sign in a guest.

The guard applies the first rule that fits (`guest` in `guest.go`), to a marked account always and to anybody else where
the domain rule would refuse:

| # | Case | Answer |
|---|---|---|
| 1 | guest access is off, or the provider stands for no single Entra tenant | `sso_domain_not_allowed` |
| 2 | no Entra claims or another tenant; no object ID; no home tenant, the provider's own, or the one of personal accounts | `sso_guest_not_proven` (`tenant`, `object`, `home`) |
| 3 | the account is a guest's: organization, tenant, object and home tenant are the stored ones | let in, else `sso_idp_mismatch` |
| 4 | any other existing account: bound to nobody, to this provider, to another one | `sso_guest_has_account`, `sso_domain_not_allowed`, `sso_idp_mismatch` |
| 5 | first sight: `entra_edov` is not true, or `entra_email` is not the address of the session | `sso_guest_not_proven` (`address`) |
| 6 | first sight, read fresh: the provider is gone, retired or disabled; guest access is off now | `sso_idp_disabled`; `sso_domain_not_allowed` |
| 7 | first sight: the address's domain is reserved or verified by any organization | `sso_domain_not_allowed` |
| 8 | first sight with `invited`: no pending organization invitation to this address | `sso_guest_not_invited` |
| 9 | first sight, otherwise | let in |

**Guest sessions.** A guest must sign in through the organization's provider, even when the
organization does not enforce SSO for its other members. Password sessions and sessions from
another provider are refused with `sso_idp_mismatch`, before the rules about accounts (`guestSession` in `guest_session.go`). So is a
person without an account whose session came no such way while the token has the claims of a configured provider's tenant: a
refused guest does not get an ordinary account by setting a password. A guest's personal tokens are refused with
`sso_domain_not_allowed` while guest access is off, the organization or operator has disabled the
provider, or the provider is being removed. This restriction applies to all of the guest's work,
not just requests for resources in the organization that brought them in. Both refusals also hold for a guest whose
provider an older version removed without releasing the account; an operator deletes such an account. The mark is read
from the account, not concluded from the cached rules, so a replica that does not know the provider yet refuses a guest's
password session too. Only the answer that an account is no guest's is kept (`unmarked`, one hour): such an account never
becomes one. A site without single sign-on therefore reads each person's account once an hour for the guard.

**Guest sign-in discovery.** The console can look up the guest sign-in provider from an
organization invitation link or the organization's `/sso/<alias>` sign-in address. Only an
active Entra provider with guest access enabled can be found this way. An invitation to an
address in any verified or reserved domain does not offer guest sign-in. Email discovery
continues to look up verified domains only; it does not identify a guest's provider.

The [sign-in drill](ci-release.md#the-sign-in-drill) goes this way with a real Keycloak, from the setting to the removal of the
provider.

**Providers of the realm** (`realmProvider` in `guard.go`). The `idp` claim names
whatever provider the Keycloak session came through, and the operator may add
providers to the customer realm for everybody (Google, Microsoft, GitHub). An alias
that is no organization's is looked up in the realm itself, with the service account
that manages the organizations' providers (`GET identity-provider/instances/{alias}`,
one answer kept a minute), so the operator configures nothing in ProxCloud. The guard
then decides, on every request:

- the realm holds it and it is enabled (the answer names the alias asked about and
  says `enabled: true`; any other answer reads as turned off): the session is judged
  like a password session. No domain gate, the enforcement loop as above (`sso_required` for a
  covered person, break-glass exempt), and `sso_idp_mismatch` when the account is
  bound to an organization's provider, enforcing or not;
- the realm holds it and it is turned off, or the realm does not hold it (the
  operator deleted it): `sso_idp_disabled`, also when no organization has a provider.
  Were "not there" accepted with none, deleting a turned-off provider would let its
  sessions back in;
- the lookup fails: `sso_unavailable`.

The customer console shows the refusal and, for `sso_unavailable`, a **Try again**
button that retries the refused request and the first sign-in user initialization in
place, without reloading the page. The operator console and the Admin API are outside
this guard.

This ends sessions whose `idp` claim names the provider, nothing else. An API token
of such an account carries no `idp` and keeps working until its owner deletes it or
it expires. While no organization has a provider, a `/mcp` token of a client without
the `proxcloud-sso` scope has no `idp` claim either and passes the shortcut for as
long as Keycloak renews it; next to an organization provider it is
`sso_scope_missing`.

An alias that starts with `org-` (`user.OrgIdPPrefix`, the prefix of every alias
ProxCloud issues) is never looked up and never one of these: it is an organization's
provider this replica's rules do not know yet, and must stay under the
verified-domain rule (refused next to an organization provider, and as before
accepted while there is none). Rules without any provider are read again for such an
alias (`readSnapshot`), so the first people of the site's first provider are checked on
every replica. The alias of a draft, a provider that was never saved, is always refused (`sso_idp_disabled`):
Keycloak has the instance shortly before the first save is stored, and may keep it when that save breaks off. Only an alias with that prefix is written to `users.ssoAlias`
(`user.OrgAlias` in `FromClaims`) and read back as a binding, so a provider of the
realm never binds an account and never counts in `covered`. A row where an older
version stored such an alias reads as not bound. A provider the operator named in
the `org-` prefix is the exception: with no organization provider its sessions pass
the shortcut and bind their accounts to that alias, and under any other alias these
accounts are then `sso_idp_mismatch` (the self-hosting page says what to do). First
sign-in through a provider of the realm joins nothing: `Service.Provision` acts only
on an organization's alias.
Whether the address counts as verified comes from the token's `email_verified`
alone, never from the provider's name. The realm job (`files/keycloak-sso.json`) adds
two flows for these providers: `proxcloud first login` links an address that already
has an account only after a sign-in to that account (no automatic link, no mail link,
no profile page), and `proxcloud post login` asks for the account's one-time code.
While the realm has a mail server the page of that sign-in offers "Forgot password?",
and a reset finished in the same browser counts as the sign-in. The third flow,
`proxcloud reset password`, asks for the account's one-time code between the mail and the
new password, where Keycloak's own reset flow sets up a new one without it. The job puts
the realm on it (`resetCredentialsFlow`) in the Keycloak ProxCloud installs only.
Organizations' providers get `proxcloud first login` too (`orgFirstLogin` in
`service.go`): on every save, and in the reconcile for an instance made before the
realm had it. Without the flow they get Keycloak's stock `first broker login`, logged;
no save or reconcile moves one back, also when the flows cannot be read. Their Trust Email stays the organization's:
where Keycloak has it on and the database does not, the reconcile turns it off. The job
also keeps the address fixed (username editing off, **Update Email** disabled) and gives
the service account `view-realm`, read only.

**Pins** (`platform.go` in `internal/platform/sso`). At API start and in the 5-minute
reconcile, every instance of the kinds `google`, `microsoft` and `github` outside `org-`
gets the two flows (each only when the realm has it), sync mode `IMPORT`, Trust Email
(Google on, Microsoft and GitHub off), the essential claim `email_verified=true` on
Google, **Pass login_hint** on, link-only and stored tokens off. Each write is audited
(`sso.platform_provider_pinned`, the replaced values in `changes`). The tenant, the
client and other kinds are not touched. With the realm's `verifyEmail` on, Microsoft
and GitHub instances are turned off, audited: Keycloak would prove their unchecked
addresses by mail. In between, `realmState` answers "off" for such an instance whose
Trust Email or sync mode is not the pinned value. The sweep (`SweepForeignUsers`) also
deletes an account a provider of the realm made for an address in the verified domain
of an organization that enforces SSO, when it has no ProxCloud user, no credential and
no second link. `GET /api/v1/auth/providers` (public) lists the Google instances that
are on, not hidden, with Trust Email and sync mode at the pinned values, one answer a
minute; `GET /api/v1/admin/sso/platform`
(`admin:sso:manage`) is the operator's read-only list with its warnings. The operator's
steps are in the self-hosting
page [Single Sign-On](../web/client/src/docs/content/self-hosting/sso.md#sign-in-providers-for-everybody).
In the API log, `could not read the realm's flow list` means the list itself failed;
its `reason` distinguishes a missing endpoint, timeout, cancellation, or another
request failure. Only `flow list read successfully but expected flows are missing`
means Keycloak returned a list without the expected aliases named in `missing`.
These messages do not change how provider bindings are reconciled.

**Mail server of the customer realm** (`realmmail.go` in `internal/platform/sso`). Only
with `PROXCLOUD_SSO_KC_MANAGE_MAIL=true`, which the Compose install and the chart
(`keycloakx.enabled` with `auth.sso.enabled`) set for the Keycloak they run, together with
the role `manage-realm` of the service account in the customer realm. The bundled Keycloak
of a chart with `auth.sso.enabled` off is not touched. `SyncMail` brings the realm's `smtpServer`
to the portal's mail settings (`mail.Gateway`) at API start, in the 5-minute reconcile
and after an integration is saved or deleted, under an advisory lock so that one replica
writes at a time. It turns `resetPasswordAllowed` on with the first server and off
without one. `sso_realm_mail` holds what ProxCloud wrote last, the password encrypted: a
server in the realm that differs from it was set by hand and is left alone, and a password
changed in the portal is found there. Keycloak masks its own, so one changed only in
Keycloak is not seen, and the portal's next change overwrites it. No first server is set
while an organization's provider is on Keycloak's stock first-login flow; the link is then
off too. A write also sends back, as just read, the realm's `attributes` and its two device
code settings, which Keycloak otherwise puts back to its defaults (`KCAdmin.UpdateRealm`).
Each write is audited (`sso.realm_mail_updated`) without the password. The operators' realm is not touched:
`manage-realm` there would reach all of Keycloak. The steps for operators are in
[Password reset mail](../web/client/src/docs/content/self-hosting/sso.md#password-reset-mail).

**Role mapping.** `organization:manage_roles` lets a member configure single sign-on. When they
set or change the default role, the group mappings or the claim those mappings read, they must
hold every permission of each custom role in the resulting mapping (`org.Policy.RequireRoleWithinOwn`).
The same holds when they turn on provisioning, enable a provider that has it on, or switch
`guestAccess` to `all` with provisioning on: the saved mapping takes effect then. Only that
combination grants guests the mapped or default role and default projects automatically. The
`member.auto_provisioned` audit event then includes `tenantId`, `objectId` and `homeTenantId`.
Without provisioning, `all` gives a guest an account but no membership. Guests cannot serve as
break-glass owners. A guest who is a member follows the [mapped groups](#groups) like any other member.
`MEMBER` is always allowed. Selecting `Basic` for a new or changed mapping requires access grants to be enabled; unchanged mappings keep working when disabled. A member can change other settings without holding the permissions
of the saved roles. Verifying a new domain extends the mapping to new addresses, so the same
check applies. Removing a provider keeps the verified domains but not the mapping.

**Removing an Entra provider with guests.** Make somebody who is not one of its guests an owner
before removing the provider. Removal revokes the guests' API, registry and access tokens and sandbox keys,
removes them from the organization and its projects, and clears their email verification in
Keycloak and ProxCloud. Other members keep their access and tokens. Former guests keep their
accounts, but must verify their addresses again before those addresses can be used for invitations.
A guest's first account row, memberships and credentials (API tokens, project tokens, registry tokens and
sandbox keys) are written under the provider's advisory lock and only while the provider is not retired
(`user.Repo.GrantToGuest`). A request that was under way waits for the removal and is then refused, also when it reads
the account only after the removal released it, so none of these outlives the provider.
If removal fails after the provider is retired, retry **Remove single sign-on** to finish cleanup.
The retired provider and the remaining guest bindings stay blocked during cleanup.

**An address that only an organization's provider vouched for.** With **Trust email**, Keycloak calls the address of
an account verified because the provider said so. If the guard refuses the person, no account exists here, and a
password must not turn that into a confirmed address. So every organization provider has a mapper that marks the
Keycloak accounts it creates (user attribute `sso_origin`, the provider's alias; only an administrator sees it, and no
token has it). An instance that is new, made again or found off stays off in Keycloak until it has all its mappers. An account that
existed before and was linked after a sign-in to it gets no mark. Keycloak can refuse (`400`) to write an account back, for
example for a name that the realm's profile does not allow. When the mark has to be written or taken off for an account
that was never used here, and it holds nothing but the link to the provider, the account is deleted instead, with a
warning in the log; the person gets a new one at the next sign-in. A first sign-in at the same moment either comes first, and the
account stays, or is refused with `401`. When the answer to the delete is lost, a sign-in with that account stays refused until the
next pass has deleted it or found it in order. An account whose credentials Keycloak does not list is not deleted. Any other account that cannot be written stops the
change after the rest was tried, and the log names the account's id and Keycloak's status. Before the first row of a person is written for a
session that no organization's provider opened, `FirstSight` in `guest_session.go` reads the Keycloak account and the
stored provider, not the cached rules:

| The Keycloak account | Result |
|---|---|
| no mark, verified | an ordinary account with a confirmed address |
| marked, the provider exists | `sso_idp_mismatch`, unless the address is in a domain that the provider's organization has verified |
| marked, the provider is gone | the verification and the mark are cleared in Keycloak; an ordinary account with an unconfirmed address, also with a token issued earlier |
| not verified any more | an ordinary account with an unconfirmed address |

The person then confirms the address by mail. If Keycloak does not answer, the first request gets
`sso_unavailable`. Accounts that exist here are not touched, and a site that never had an organization provider asks
nothing.

The provider cannot change the address of an account that exists: its instance has sync mode `IMPORT`, set on every
save and by the reconcile for an older instance with `FORCE` (`syncInstance`), before any account is marked. Under `FORCE`
Keycloak gives a linked account the address of each later sign-in and, with Trust Email, calls it verified, whoever made the
account. The mappers for groups and Entra's claims have `FORCE` of their own and still follow every sign-in.

With Trust Email off the mapper writes `unproven` instead of the alias, which counts as no mark. A save reaches Keycloak
before the database, so one that the database refuses can leave Trust Email on in Keycloak only. `syncInstance` turns it
off there, before accounts are marked and in the same write that turns a stopped provider on again. It never turns it on: that is for a
save, which writes the mark first. Once it is off, the reconcile sets the mapper back to `unproven` for new accounts; it
looks at the mapper on every pass, so a refused write is tried again. Accounts that exist keep their mark.

A provider from before the mark gets the mapper at the next reconcile, which also marks its linked accounts that
have a verified address and no row here (`markAccounts`). Nobody can tell any more which of these had proven the address
on their own: they count as the provider's. Until that is done, and while the realm does not have the attribute
because the realm job has not run, a link to the provider counts as the mark, and removing the provider clears the
verification of these accounts.

The foreign-user sweep skips Keycloak accounts created less than ten minutes ago so it does not
remove a guest who is still completing their first sign-in. Removing a provider does not wait: it
turns the provider off in Keycloak, removes the accounts of any age that it made for addresses
outside the organization's verified domains and that hold nothing (no ProxCloud user, no
credential, no second link), clears the verification of the remaining ones if the provider is from
before the mark (see above), and then deletes it. If the provider cannot be turned off, the removal
fails before it looks at the accounts. If one of them cannot be checked, or a user deleted meanwhile
changed the list, it fails and the provider stays off. Retry it in each case. The sweep passes over
a provider that is being changed or removed.

**Provisioning** (`Service.Provision` in `internal/platform/sso/service.go`). With
`autoProvision` on, the first sign-in through an organization's IdP of someone not yet in
the organization adds them with the role the groups pick (never one that can manage
members, roles or service accounts), and, unless the role is `Basic`, adds them as project `MEMBER` to each of the provider's
`defaultProjectIds` that is still a project of the organization (a project deleted or
moved since is left out). This happens only at that first sign-in: someone already in the
organization is never changed, and editing the list later neither adds members to
projects nor removes anyone. `PUT /organizations/{id}/sso` checks the list when it is
saved, `400` for an id that is not a project of the organization, or that the caller
cannot see and the stored list does not hold; a body without
`defaultProjectIds` keeps the stored list and `[]` clears it.

## The Admin API gate

`/admin-api/v1` sits behind an extra authorization gate on top of `Enforce`
(`internal/platform/adminapi/adminapi.go`, `gate`). A request passes when **either**:

- it authenticated via **SigV4** (`RequestContext.SigV4KeyID` is set), **or**
- it carries a **JWT from the admin-api realm** — `Issuer` equals the configured
  `auth.admin-api` issuer **and** `azp` equals the `auth.admin-api` client id
  (`proxcloud-admin-api`).

Everything else returns `403`. So a valid customer (`auth.main` realm) token
authenticates at the platform level but is still refused at the Admin API gate.

On the realms the chart (`keycloakConfigCli`) and the Compose install derive,
`proxcloud-admin-api` has no flow at all: no redirect and no password grant, and
`proxcloud-admin` takes the redirect only. A script or machine therefore uses an
Admin API key (SigV4, see [HMAC keys](#hmac-keys)); `deploy/seed/seed-operator.py`
and the installer do. On your own identity provider the bearer path works with
whatever flow you give that client.

```mermaid
flowchart TD
    r[Request to /admin-api/v1] --> rc{RequestContext?}
    rc -->|nil| f1[403]
    rc -->|SigV4KeyID set| ok[Allow]
    rc -->|JWT| chk{issuer == admin-api issuer<br/>AND azp == admin-api client}
    chk -->|yes| ok
    chk -->|no| f2[403]
```

## Public-path whitelist (`permitAll`)

`IsPublic` (`pkg/auth/auth.go`) lets a fixed set of paths bypass bearer
enforcement. On these paths a valid token is still processed if present (some DTOs
vary by auth), but no credential is required.

**Exact paths:**

| Path | Why |
|------|-----|
| `/error` | Error rendering |
| `/livez` | Liveness target of the API port (`cmd/api/main.go`); static `ok` |
| `/api/v1/platform-configuration/default` | Bootstrap config for the login page, and whether project metrics are on |
| `/api/v1/internal/registry/token` | The container registry's token service (the Basic header carries a [registry login](#container-registry-logins)) |
| `/api/v1/iam/token` | The token exchange of [workloads](api.md#workload-identity) (the workload's identity token in the form is the auth) |
| `/.well-known/oauth-protected-resource` | RFC 9728 resource metadata for MCP |
| `/.well-known/oauth-protected-resource/mcp` | The same document, at the RFC 9728 form with the resource's path |
| `/api/v1/admin/billing/configuration/countries` | Public reference data |
| `/api/v1/admin/billing/configuration/currencies` | Public reference data |

**Prefixes:**

| Prefix | Why |
|--------|-----|
| `/openapi.json` | OpenAPI 3.1 document of the customer API |
| `/mcp` | MCP endpoint (the MCP handler runs its own dual-scheme gate) |
| `/api/v1/auth/` | Login / auth callbacks (owned by the IdP flow, not bearer-protected) |
| `/api/v1/download/` | Signed download links (the token in the URL is the auth) |
| `/api/v1/nocloud/` | Server seeds for cloud-init (the per-VM seed token in the URL is the auth) |
| `/api/v1/console/` | VNC and serial console WebSocket proxy (the console token is the auth). The token is for the person who asked for it: without the permission to open a console, or when the Proxmox provider no longer has the address the console was opened at, it answers `404`, and an open console is closed within about 20 seconds after they lose it, and when the permission cannot be checked |
| `/api/v1/callbacks/auth/` | Web SSO callback (not configured, answers `501`). The payment confirmations under `/api/v1/callbacks/payment/` need the customer's bearer |
| `/api/v1/admin/onboarding/` | Onboarding **status** read (the setup mutations are not exposed) |
| `/api/v1/internal/sandboxes/` | sandbox-proxy's wake call (a sandbox provider's `proxyWakeToken` is the auth) |
| `/api/v1/internal/functions/` | sandbox-proxy's function wake and activity calls (a sandbox provider's `functionWakeToken` is the auth, never its `proxyWakeToken`) |
| `/e2b/` | E2B-compatible sandbox API (a project's `e2b_` sandbox API key is the auth, see below) |

`/api/v1/admin/job/` is **not** public: it needs an admin credential (a SigV4 hmac
key or a bearer from the admin / admin-api realm); a client-realm bearer gets `403`, and so
does an operator whose [role](#operator-roles) does not hold the permission of the job.

CORS preflight (`OPTIONS`) is answered `204` **before** enforcement, so it never
`401`s (`internal/server/server.go`, `corsMiddleware`).

## HMAC keys

HMAC key pairs authenticate the Admin API (SigV4) and the MCP admin toolset
(`pk.sk`). Shape:

- **id / access key:** `pk` + 32 hex chars (an MD5 digest) — e.g. `pk3f2a…`
- **secret key:** `sk` + 40 hex chars (a SHA-1 digest) — e.g. `sk9c81…`

Stored in the `hmac_keys` table as `{ _id: <pk>, secretKey: <sk>, description,
createdAt }`. The secret is returned **once at creation** and never re-served in
full by the read endpoints.

Create a key three ways:

- **Admin console** → System → API keys, which calls `POST /api/v1/admin/hmac-keys`
  (permission `admin:hmac_key:manage`, and only for an operator who holds every permission,
  see [Operator roles](#operator-roles)). See `internal/platform/admin/hmackey.go`.
- **Operator management port** → `POST :8081/debug/gen-hmac-key?description=...`
  (only registered when job debug triggers are enabled). See `cmd/api/main.go`.
- **Shell in the API pod** → `proxcloud-api admin-key create -description <text>` prints
  `{id, secretKey}` once. It talks to PostgreSQL through `PROXCLOUD_DB_URL`, so it is as
  privileged as that shell and needs no first login: the installer uses it to register the
  provider ([install.md](install.md)). See `cmd/api/adminkey.go`.

Resolution at request time is a single `hmac_keys` lookup by `_id`
(`cmd/api/main.go`, `hmacLookup`), wired into both the SigV4 verifier
(`SetHmacLookup`) and the MCP gate.

SigV4 needs the secret back, so it cannot be hashed like a client token. It is stored encrypted
with the data-at-rest key (`admin.SealHmacKey`), and rows still in plain text are converted at API
start. A row that does not decrypt, because the key changed, fails authentication.

## RFC 9728 discovery (MCP OAuth)

A `/mcp` request without a credential returns:

```
401 Unauthorized
WWW-Authenticate: Bearer resource_metadata="<api-base-url>/.well-known/oauth-protected-resource"
```

A request that sends a credential the server refuses gets `401` with
`WWW-Authenticate: Bearer` and the reason in the error body
(`{"errors":{"code":401,"message":"..."}}`), and no `resource_metadata`: a sign-in
does not mend a wrong key, and a client that followed the pointer would open a
browser instead of showing the reason. The gate sees only the credential's shape
(`Enforce` makes a refused one anonymous), so there are three reasons: a key
(a `Bearer` value that starts with `pk`, so a mistyped key counts) that is
mistyped, deleted, expired, of another site, a read-scope personal access token,
refused by an organization's sign-in rules, or not checkable yet (the main realm
is not discovered in the first seconds after a restart); a token that has
expired, is of another site or realm, is refused by an organization's sign-in
rules or cannot be checked yet; a credential outside `Authorization: Bearer`
(another scheme, or a key in another header). A refused credential never reaches
a toolset.

That metadata document (served publicly to `GET` and `HEAD`, also at
`/.well-known/oauth-protected-resource/mcp`, where a client that builds the URL
from the resource's path asks) advertises the one authorization server a client
should use, the customer realm (none when `auth.main` is not set):

```json
{
  "resource": "<api-base-url>/mcp",
  "authorization_servers": ["<auth.main issuer>"],
  "bearer_methods_supported": ["header"]
}
```

Compliant MCP clients then run discovery and a PKCE loopback-redirect flow against
that realm and return with a Bearer JWT. The realm job (chart `keycloakConfigCli`,
the Docker Compose install, the development `docker-compose.yml`) creates the
public client `proxcloud-mcp` there (`files/keycloak-sso.json`): PKCE S256
required whatever `keycloakConfigCli.requirePkce` says, the standard flow only (no
password grant, no implicit flow), redirect URIs `http://127.0.0.1/*` and
`http://localhost/*` (Keycloak takes any port on these two, RFC 8252). The user
gives that client id to the MCP client. A client that only registers itself needs
the realm's client-registration policies to allow it; Keycloak's defaults refuse
it. A client-realm token drives the client toolset. The admin realm is not
advertised: an admin-realm token from an MCP client does not drive the admin
toolset, because the admin routes still require `azp` = the admin console client
(`adminContext`) and the Admin API `azp` = the admin-api client, so operators use
an API key, and a client offered two realms takes the first.

### Tokens issued for `/mcp`

The gate takes a customer's sign-in token as issued for `/mcp` when its `aud` holds
`proxcloud-mcp` or its `azp` is `proxcloud-mcp` (`bound` in `mcp.go`). The realm job gives
the client `proxcloud-mcp` an audience mapper, so its tokens hold both; the `azp` alone
is for a realm where the job has not run since. A personal access token is made for
agents and always passes. A token of the operator realm is not checked: the admin tools
need the console client's `azp` anyway.

A token of another client is let in by default, and the client is named in the log once
per start (`mcp: a client signs customers in with tokens that are not issued for /mcp`).
With `PROXCLOUD_AUTH_MCP_REQUIRE_AUDIENCE=true` it is answered `401` with the reason and
no pointer to the sign-in. The switch is off by default because agents may use clients
the platform does not know (made by hand, or registered by themselves), and only the
realm's operator can give those the audience. The steps are in the
[MCP reference](../web/admin/src/docs/content/reference/mcp-server.md#only-tokens-issued-for-this-server).

### In-process tool dispatch

MCP tools are declarative rows (`tools_client.go` and the `tools_admin*.go` files)
that map to existing REST endpoints. Each call is dispatched **through the full router
in-process**, so org/project policy, DTO shapes, and audit behave exactly like the
public API. JWT and personal-access-token principals dispatch with their own bearer,
on a context marked by `auth.WithMCPDispatch` so `verifyJWT` skips the `azp` binding
for exactly the token `/mcp` accepted (an HTTP caller cannot set the mark); API-key principals
dispatch with a SigV4 signature minted on the fly from the validated pair
(`pkg/auth/sigv4sign.go`, `SignSigV4`, using the conventional `us-east-1` /
`execute-api` scope). The call keeps the caller's address and `X-Forwarded-For`, so the audit
log names where it came from.

## Customer SPA login (PKCE) sequence

```mermaid
sequenceDiagram
    participant U as User
    participant SPA as proxcloud-ui (SPA)
    participant KC as Keycloak (customer realm)
    participant API as ProxCloud API

    U->>SPA: Open app
    alt the tab has no session and has not asked yet
        SPA->>KC: Authorization Code + PKCE, prompt=none (redirect, once per tab)
        KC-->>SPA: Authorization code, or login_required (no session there)
    end
    opt login_required: the console's login page, then a click
        SPA->>KC: Authorization Code + PKCE (redirect)
        U->>KC: Authenticate
        KC-->>SPA: Authorization code (redirect back)
    end
    SPA->>KC: Exchange code + verifier
    KC-->>SPA: Access token (JWT)
    SPA->>API: GET /api/v1/... (Authorization: Bearer <jwt>)
    API->>API: Enforce: verify vs realm verifier (issuer+sig+exp)
    API->>API: Build RequestContext (sub, email, issuer, azp)
    API-->>SPA: 200 + data envelope
```

The admin console signs in the same way. A tab with no session of its own (a new tab, a bookmark) first
sends the authorization request with `prompt=none`, once per tab (the mark is in `sessionStorage`): with
an identity provider session it gets the code and no page is shown; without one the provider answers
`login_required` and the console shows its login page, whose button sends the request above. The page
asked for comes back in the OIDC state, as a path of the console only. An invitation link of the
customer console skips the first request and shows its own sign-in page.

## Configuring the external IdP

Each realm is a pair of issuer URI + client id. They can be set via config file
(`auth.main.oauth2.*`, `auth.admin.oauth2.*`, `auth.admin-api.oauth2.*`) or env
(`AUTH_MAIN_OAUTH2_ISSUER_URI` / `_CLIENT_ID`, and the `AUTH_ADMIN_*` /
`AUTH_ADMIN_API_*` equivalents). See `docs/configuration.md`.

In Helm, when bringing your own OIDC provider (`keycloakx.enabled: false`), set:

- `auth.main.issuer` → the **customer** realm issuer
- `auth.admin.issuer` → the **operator** realm issuer
- `auth.adminApi.issuer` → the machine **Admin API** realm issuer
- client ids stay on `auth.main.clientId` / `auth.admin.clientId` /
  `auth.adminApi.clientId` (defaults `proxcloud-ui` / `proxcloud-admin` /
  `proxcloud-admin-api`)

The auth domain and admin domain are independent and may differ. On the external
IdP you must create, per realm, a public OIDC client (standard flow + PKCE) with
the matching client id, redirect URIs, and web origins; the chart provisions
nothing on an external provider. The provider must answer a `prompt=none` request without a session
with `login_required` (or `interaction_required`, `consent_required`, `account_selection_required`):
any other error shows "The sign-in did not finish" on the login page of every new tab. See `deploy/charts/proxcloud/values.yaml` and the
chart README for the full checklist.
