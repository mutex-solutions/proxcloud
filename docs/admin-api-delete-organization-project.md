# Admin API: deleting organizations and projects

The Admin API `DELETE` of an organization and of a project, implemented in v0.17.
The section "Before v0.17" describes the code the design started from; everything
after it is the behaviour of the code. The rules behind it: the product is changed
to match one designed behaviour, not the reference docs to match the code; and an
unknown id answers `404`.

**Where the implementation differs from the design as first merged**, each because the
code showed the design unsafe or unworkable:

- The sweep keeps a project's document while teardown leaves cloud resources.
  Retryable leftovers stay `DELETE_IN_PROGRESS` with a stored retry time.
  If only leftovers requiring operator action remain, the project stays `DELETED`
  with its resource records intact. A `DELETED` project with no resource rows needs
  only document removal.
- An SSO **draft** does not refuse the organization delete. `sso.Service.Draft` stores
  one whenever the SSO page is opened, the console offers no way to remove it, and
  the Admin API has none: every organization whose SSO page was ever opened could
  not be deleted. A draft was never sent to Keycloak; it is deleted with the
  organization and its alias retired in the same transaction.
- `SaveIfStatus` is not enough to keep a project's organization safe. `Repo.Save` and
  `SaveIfStatus` wrote `organizationId` and `billingProfileId` from a read that may
  be older than a move, so a rename (or a delete-now) sent during a move put the
  project back into the organization it had left, which could be deleted by then.
  Only `MoveToOrganization` writes the organization there now, with the profile that
  goes with it (`Repo.MoveIfStatus`). The customer's billing profile change writes the
  profile alone (`Repo.ChangeBillingProfile`), and only while the project is still in the
  organization it was read in (`409` otherwise): the profile belongs to that one.
- The console's `projectUpdate` had the same flaw, and could write to a project whose
  deletion started after its read: it writes the organization only when the request
  changes it, and writes at all only while the project is still in the organization of its
  read and the stored status is not a deleting one (`409`).
- `pgdoc` matched a `$regex` on `_id` against the document, which never holds its id:
  the `sandbox_safety` delete below would have matched nothing, as the abuse
  sweep's own did. It matches the id column now.
- The write guards cover the console's project manager too (`/admin/projects/manage`,
  its `remove` and `invite`): the same membership writes by another route.

## Before v0.17

### Organizations

| Surface | Route | Behaviour |
|---|---|---|
| Admin API | none | `DELETE /admin-api/v1/organizations/{id}` answers `405` `METHOD_NOT_ALLOWED` with `Allow: GET, PUT` (`adminapi.go` `Routes`; checked by `TestMethodNotAllowedNamesTheRouteTablesMethods`). |
| Operator console | `DELETE /api/v1/admin/organizations/{id}` | `admin:organization:delete`. `400` with "Cannot delete organization with associated projects. Please delete or move all projects first." when the organization has any project (`organization.go` `organizationDelete`); otherwise deletes `organization_members` and the `organization` doc and answers `200` "Successful operation". Audited by `auditMiddleware` (`audit_mw.go`): every 2xx `DELETE` under `/admin` writes one `ADMIN_AREA` / `PLATFORM` event, here `DELETE` / `ORGANIZATION` / the path id; no snapshot diff (the `TODO(audit)` comment in `organizationDelete` is stale). Leaves behind pending `organizationInvite`, custom `roleDefinition` rows, any per-organization SSO provider and any `org_sso_domain` claims. |
| Customer API | `DELETE /api/v1/organizations/{id}` | Organization `OWNER` only (`org.Service.DeleteOrganization`); same `400` when it has projects; deletes members and the organization, writes a `CLIENT_AREA` audit event. |

An organization's dependants today are: `organization_members` (`org` package),
custom roles (`roleDefinition`), pending invitations (`organizationInvite`),
per-organization SSO (`org_identity_provider`, `org_sso_domain`, retired aliases
in `org_sso_retired_alias`), promotion redemptions (`promotionCodeRedemption`,
keyed by `organizationId`), and its `billingProfileId`. The billing profile is
itself a separate document with its own life: bills, credit cards, transactions
and account credits point at it, and the console's billing-profile delete
already refuses a profile referenced by a bill, a project or a card
(`billingprofile.go` `billingProfileDelete`). SSO removal is not a database
delete: `sso.Service.Delete` retires the alias, deletes the Keycloak broker and
clears user aliases, each step outside a transaction and possibly failing.

### Projects

| Surface | Route | Behaviour |
|---|---|---|
| Admin API | none | `DELETE /admin-api/v1/projects/{id}` answers `405` `METHOD_NOT_ALLOWED` with `Allow: GET` (the route table has `GET /projects/{id}` only; `POST /projects/{id}/provision` is a different path and `MethodNotAllowed` matches on the request path). After this design it answers `GET, DELETE`. |
| Operator console | `DELETE /api/v1/admin/project/{id}` (schedule), `…/now` (delete now), `…/cancel` (cancel) | Schedule: `CanDelete` pre-check (deletion job running, project resolves) → `SCHEDULED_FOR_DELETION`, `scheduledForDeletionAt` now. Delete now: `DeleteNow` → `DELETE_IN_PROGRESS` with a past schedule. Cancel: only from `SCHEDULED_FOR_DELETION`. `501` when the cloud leg is not wired; `409` (`errNoDeletionJob`) whenever the scheduler is off and no debug triggers are on (`cmd/api` `SetNoDeletionJob`). |
| Customer API | `DELETE /api/v1/project/{id}`, `…/now`, `…/cancel` | The same three functions in `project.Service`, gated by project RBAC. |

The deletion itself never runs inside the request. `project.DeletionJob`
(`deletion.go`) runs every minute at `:30` (`scheduler.ProjectDeletionSpec`)
and selects `SCHEDULED_FOR_DELETION` and `DELETE_IN_PROGRESS` projects whose
`scheduledForDeletionAt` is older than the 5-minute grace
(`project.Repo.ScheduledForDeletion`). A sweep works on up to four projects at a
time. While any teardown is running and a slot is free, the sweep checks every
30 seconds for newly due projects. It tries each project only once per sweep.
If a teardown is still running after 10 minutes, the API logs a warning with
the project `id`. Scheduled and manual sweeps share a renewable lease across
replicas. Even if the run times out or the database restarts, another sweep
cannot start while a teardown finishes. A project whose deletion was cancelled
and scheduled again after the sweep selected it is left alone until its new
grace period is over.

For each project: charge what the project ran up
to `billingStoppedAt` (`ChargeStoppedProject`, native billing only; an error
keeps the project for the next sweep unless it needs reconciliation, which is
logged and the deletion goes on), run `project.Handler.TeardownProject`, then
remove the `project` doc. Any leg that reports a retry leaves the project
`DELETE_IN_PROGRESS` with its past schedule, and the next sweep retries the
whole pass (every leg is idempotent). The network leg waits up to 4 minutes for
another network change of the site; when the site is still busy then, the project
waits for the next sweep, which is an INFO line and no error.

`TeardownProject` (`teardown.go`) removes, in this order: the namespaces of its
Managed Vaults (`removeProjectVaults`; the other legs wait until they are gone);
the runs of its apps and the DNS records of these (`settleApps`: each app is `DELETING` from then on);
the project's functions (`DeleteProjectFunctions`); sandboxes and their namespace, custom
sandbox templates and paused-sandbox rows (`teardownSandboxes`); Kamaji and
DBaaS clusters (ArgoCD delete, orphan finalization, project namespace, the
project's limited backup user on the internal store); every other cloud
resource in dependency order over up to three 20-second sweeps; file shares; DNS
zones; provider anchors (Ceph RGW user, its child keys and stored credentials;
Proxmox backups, pool, networks, seeds, public IPs). On a clean pass its
sandbox API keys and load-balancer certificates are removed, the project becomes
`DELETED`, and the job deletes the doc.

A project whose `DELETED` doc removal fails is stranded: `ScheduledForDeletion`
(`repo.go`) selects only `SCHEDULED_FOR_DELETION` and `DELETE_IN_PROGRESS`, and
`DELETED` is treated as terminal, so nothing retries the doc delete. The
`DELETED` doc then blocks its organization (`org.CountProjects` counts every
project with that `organizationId`, any status) and `GET` keeps answering it.

Project-scoped rows the teardown did **not** remove (the first five below are what this change adds to it; `cloudDownload` and `nicCounter` rows still stay):

- `projectInvite` (`internal/platform/projectinvite`): rows stay. Teardown cancels
  nothing: a durable invite (`deliveryMode: project-invite-outbox/v1`) keeps its
  sealed `mail_outbox` row pending (the join-URL token is in it), and a legacy invite
  had its mail sent best-effort at creation. Accepting a remaining invite by token
  answers `404` because the project is gone. Creating an invite reads
  `GetProjectByID` and does not check the status, so a `DELETE_IN_PROGRESS` project
  can still take a new invite and its queued mail.
- `server_egress_policies` (`cloud_egress_pve.go`, `serverEgressCollection`): one
  document per server asked to filter its outbound traffic (`projectId`,
  `_id = <serviceId>/<vmid>`). Only an explicit server delete or a failed create
  calls `forgetStaleEgress`; no teardown leg does. `ReconcileServerEgress` runs only for
  `ENABLED` projects (`syncjob` walks `AllEnabled`), so after the project doc is gone
  nothing reads or removes them.
- `sandbox_safety` abuse rows (`abuse:<serviceId>:<projectId>:<sandboxId>`,
  `sandbox_abuse.go`): no expiry, and `RunSandboxAbuse` skips a project whose doc is
  gone. The `rotation:<serviceId>` rows in the same collection are provider-wide,
  not project-scoped.
- `dns_ownership` proof rows (only older than 24 h are purged opportunistically).
- `cloudIdempotency` rows (only expired ones purged).
- `cloudDownload` tokens: they expire by their own `expiresAt` (one hour; ten minutes
  for a console token) and `ByID` refuses them, but the rows are never pruned.
- `nicCounter` (`internal/cloud/metrics/pve.go`): the monthly traffic meter state of
  each public NIC, one row per `<cloudResource row id>/<public IP externalId>`
  (`resourceId` is the server row). Nothing deletes it on teardown, expiry or prune.
  It is billing meter state, kept like usage metric and meter state rows (below):
  after the server row is archived no sample reads it (the fetcher resolves the
  live `cloudResource` row), so the rows are inert history for a deleted project.

Rows that go without teardown, or are provider- or cluster-scoped: `pveQuotaReservation` (expires
by itself; `active` drops expired rows; the GPU hold of a failed restore, a row with `vmid`, does not expire and goes with
its server's delete; the GPU hold of a cluster's create, a row with `clusterClaim` and `dispatched`, does not expire either
and goes with the maintenance job `gpuQuotaHolds`, as does the GPU hold of a failed server create, a row with `gpuClaim`), `pveServerBuild` (removed when the create
ends, `endServerBuild`, or by the runner's `CleanupDead`), `providerAttachItem`
(pruned after `ItemRetention` by the `providerattach` runner), `vmTaskEvent` (pruned
after 90 days, `PruneTaskEvents`), `pveServerSeed` (retired and dropped by
`pveReleaseProjectSeeds`; one whose cleanup is pending stays retired, ciphertext
kept, and is logged for operator reconciliation), `pveSeedOperation` (provider-scoped,
keyed by the provider's service id: claimed when a seed operation starts and
deleted on completion; the sync ends a dead claim, one with an unknown write is left for an operator,
`docs/server-seed-safety.md`), `csiVolume` /
`csiGatewayCredential` and `lbGatewayCredential` / `lbGatewayState` (released with
the cluster: `csigw.Store.ReleaseCluster` marks disks deleted and revokes the
credential, `lbDropState` deletes the state; the rows themselves stay as history),
`csiTask` (`internal/cloud/csigw/store.go`, `_id = UPID`, `clusterId`: has an
`expiresAt`, but is pruned only by a later `PutTask` for the same cluster, so rows
of a deleted cluster stay), `function_proxies` (keyed by provider, trimmed after
`fnProxyKeep`).

**Kept on purpose** (not project state to clean): `function_hosts` (every host label
ever issued — a URL is never handed out again, `cloud_function.go`), the runtime and
build image pins (`sandbox_runtime_start`, `registry_pin`,
`registry_runtime_dispatch`, `registry_build_dispatch`, `registry_import_dispatch`,
`registry_prune_intent`, and the dormant `registry_snapshot_dispatch` table created
by `registrypins` `EnsureSchema`: `docs/architecture/c4/runtime-create-pins.md`
says not to delete the owner rows or clear pins by age), the seed artifact journal
(`pveSeedArtifact`, `pveSeedIdentity`, `pveSeedRecoveryPin`,
`docs/server-seed-safety.md`), the provider incidents (`pveIncidentState`,
`pveIncidentEvent`, `pveIncidentCapture`: keyed by provider, projects in their
links), settled `pveHolderOperation` rows, and everything under "What a deletion
keeps today".

(The `dnsOwnership` and `idempotency` names are the `project.Handler` fields, not
collection names.) What the teardown removes since is listed under "What changed".

### What a deletion keeps today

Bills and their items (each item carries `projectId`, `pricing.BillItem`),
`cloudResourceHistory` archive rows (written by `DeleteAndArchive`), usage
metric and meter state rows, account credits and transactions, and audit events
all stay after the project doc is removed: billing and audit history is never
deleted with the customer.

## Semantics

### Project: `DELETE /admin-api/v1/projects/{id}`

Immediate deletion through the existing deletion job: the same persisted flag
the console's Delete now sets. The request never calls a provider; it stores
the flag and answers, and the job (every minute at `:30`) charges the final
interval, tears the project down, and removes the doc.

**Preconditions and refusals**

| Order | Check | Answer |
|---|---|---|
| 1 | Route gate (SigV4 or admin-api realm) | `401` / `403` as today. |
| 2 | `id` names a `project` document | `404 NOT_FOUND` (`Not Found`, as every Admin API get). |
| 3 | The deletion job runs on this installation (`project.Service.SetNoDeletionJob` is off) | `409` code `PROJECT_DELETION_UNAVAILABLE`, message of `errNoDeletionJob`. Nothing is written. |
| 4 | Status | see below. |

| Current status | Answer | Effect |
|---|---|---|
| `ENABLED`, `DISABLED`, `SCHEDULED_FOR_DELETION` | `202 Accepted`, `{"data":{…project with status DELETE_IN_PROGRESS…}}` | `DeleteNowIdempotent` delegates to `DeleteNow`: status `DELETE_IN_PROGRESS`, `scheduledForDeletionAt` set to now minus the grace; leaving `ENABLED` stamps `billingStoppedAt` (`Repo.SaveIfStatus`) |
| `DELETE_IN_PROGRESS` waiting for a retry delay | `202 Accepted`, the project as it stands | clear the delay so the next sweep can try; this explicit retry is audited |
| `DELETE_IN_PROGRESS` with a schedule and no pending delay | `202 Accepted`, the project as it stands | no write, no new audit event (idempotent repeat) |
| `DELETE_IN_PROGRESS` without a schedule (a row flagged by an old admin delete-now) | `202 Accepted`, project as it stands | `DeleteNowIdempotent` delegates to `DeleteNow`, which gives it the past schedule it lacks, so the sweep can finish it |
| `DELETED`, scheduled, with no cloud resource on record (a clean teardown whose doc removal failed) | `202 Accepted`, the project as it stands | no write, no audit event; the next sweep removes the doc |
| `DELETED` with cloud resources on record, or without a schedule | `202 Accepted`, the project with status `DELETE_IN_PROGRESS` | handed to the job again, as the first row: another teardown |

The Admin API audits a request that queues a deletion or advances a retry, not an
unchanged repeat. The customer API and console keep calling `DeleteNow`, which
still refuses `DELETE_IN_PROGRESS` with a schedule and `DELETED` with `400`
("Project is deleting/deleted. Cannot delete it").

If teardown leaves resources with a retryable deletion path, or an image that the
container registry does not delete yet, the sweep tries again in 10 minutes,
then 30 minutes, then every hour. The project document stores the next attempt time and backoff step so restarts and replica changes do not reset
them. `project_deletion_incomplete` logs once per incomplete attempt, with the
reason and `nextAttemptAt` when scheduled. An expected wait is no failed attempt: while
a managed Kubernetes or database release, another change of a cluster, the container registry,
a Vault, another network change, a function build, a template worker that is seen running, a
function domain, the DNS record of a certificate order or a runner pool still needs time,
every sweep looks again and logs an INFO line with the reason, also after an incomplete
attempt. More than four hours after the project's schedule the line is an ERROR with
`project_deletion_incomplete` and `scheduledForDeletionAt`, each minute until the wait
ends: see whether what it waits for hangs. The backoff step stays for the next failure. When a pass has both a failure and a
wait, the failure counts. A managed Kubernetes cluster whose
deletion is still retryable keeps its Proxmox pool and network in place. A
previously `DELETED` project with a schedule and resources left can also resume.
With no resources left, the sweep retries only document removal.

If only leftovers with no safe deletion path remain (missing provider or binding,
unsupported resources, or a refusal to delete an unverified legacy cluster or
database), the sweep keeps the document, logs that operator action is needed,
and does not try teardown again automatically. Existing migration and Metal
holds, Vault and provider identity checks, and asynchronous release guards still
apply. After resolving a blocker, submit the Admin API `DELETE` again to queue a
pass without waiting for any delay. Retrying an incomplete teardown does not
run final billing again or send another customer notice.

A concurrent status change between read and write is a `409 CONFLICT` ("The
project changed meanwhile. Try again") from `SaveIfStatus`. A repeat after the
doc is gone answers `404`, like any unknown id: the caller reads `GET
/admin-api/v1/projects/{id}` and treats `404` as "deleted" only after it saw the
project before. The Admin API offers no schedule-with-grace and no cancel: those
remain console and customer-API actions; a caller that wants them uses the
existing routes.

**Cascade order executed by the job** (unchanged code, stated as the contract):

1. final charge for the interval up to `billingStoppedAt`;
2. project functions (all sandbox locations, records, rows); then the stored keys on
   every provider whose data a finished Remove, or an apply that switched object
   storage off, has deleted: no later step asks such a provider
   ([managed-services.md](managed-services.md#what-a-remove-ends));
3. sandboxes, their namespace, custom templates, paused-sandbox rows;
4. Kamaji and DBaaS clusters, their finalization and project namespaces, the
   project's backup user on the internal store (its backups there go after
   the days each database kept them);
5. remaining cloud resources, dependents first (load balancer clusters,
   databases, stacks, servers, floating IPs and public addresses, ports,
   snapshots, volumes, shares, subnets, networks, routers, then leaves),
   up to three sweeps;
6. file shares (they wait while the NAS does not show the parent
   dataset, or still has the dataset of a share that its list leaves out), DNS zones.
   Then the DNS records of the project's apps are looked at again (`appNamesLeft`): while one
   may still point at an address of the project, the Proxmox part of step 7 waits and the project stays
   `DELETE_IN_PROGRESS`. A customer's zone whose token no longer works is given up and does not hold it back. A
   zone of the site with such a token does, until an operator enters a working one;
7. provider anchors: Ceph RGW user and child keys and stored credentials,
   Proxmox backups/pool/networks/seeds/public IPs (the pool waits while the
   backup store is active on no online node, or while the token may not see
   the backups of a VM in the pool). The Proxmox part starts only when every VM on record is in the
   project's pool or proved gone, also one that a failed create of an app's server may have left
   (`data.createBuild`, `appLeftVMs`). Both parts also run for a provider on which a provisioning of the
   project failed or was cut off (`provisionFailures`) without a binding: the pool and the default security
   group, or the store user and its stored key, are made before the binding. Such a provider has to answer
   or be removed from the platform. After a good Proxmox part the stored settings of the project's
   apps (`app_instance`) go; a failure there keeps the project `DELETE_IN_PROGRESS`. The reverse names of
   the released addresses are left to the job `reverseNames`, which takes them out of the DNS;
8. project invitations (`projectinvite.DeleteForProject`, under the invite
   decision lock, cancelling persisted outbox rows in the same transaction): a
   failure joins the retry decision, so the project stays `DELETE_IN_PROGRESS`.
   The container registry in the same way (`teardownRegistry`): the project's
   tokens (those of its members, its clusters and its builds), then every tag and
   image, then the row that bills them. A pass from just before the deletion holds
   for 5 minutes, and the registry front may take up to 20 more to hand on a manifest
   that came with it. Nothing would ever remove such an image, so the portal records
   before each right to push (a login's pass, a build, a mirror, its own tags) until when
   such a push can end: `registryPushesUntil` in the project's row, written at most once a
   minute, 27 minutes ahead. Until then the project stays `DELETE_IN_PROGRESS`, and a sweep
   after that looks again. A project nobody could push into does not wait. A project without
   a record, from before this version, waits until 26 minutes after it left `ENABLED`, unless
   it never had a login that can push, a build, a mirror or a repository. The
   project's answers carry the wait as `deletionWait` (`deletion_wait` in the Admin API) with
   `reason`, `message` and `until`. Nothing is charged for that time: the final charge ends at
   `billingStoppedAt`. A large registry takes several sweeps,
   which empty one repository after the other. Each goes on with the tags that are
   left, and the images whose tag is gone wait in `registry_teardown_cleanups` until what is
   attached to them (signatures, SBOMs) is deleted too. Once no such push can come any
   more, a sweep begins behind the last repository that is done (`registryEmptied` in
   the project's row). Zot writes the whole index of a repository for each image it deletes, so the
   time grows faster than the number of images: some minutes for 5,000 in one
   repository, many hours for 50,000. Why a sweep failed is shown at the project in
   the operator console. A `401` there says that the registry does not accept the
   platform's login: its key or host name is not the provider's, or a clock is wrong.
   When the registry fails on an image
   whose tags are gone already, the deletion does not wait for it: a warning is
   logged, nobody pays for it, and the registry's clean-up takes it once its push is
   more than 7 days old. That clean-up keeps an artifact that names a subject, such as
   a signature, so the deletion does wait for one of those and tries it again. The registry refuses
   to delete one that is inside an index. When nothing names that index, the deletion
   waits until the clean-up has taken it, 8 days at most: an index that names a subject
   itself is never taken. Then the attachment stays too, and a warning is logged.
   Zot takes some indexes that it cannot read and answers `500` for them from then on,
   also to a delete. The deletion goes on with everything else and tries such an index,
   or a tag that names one, again for 8 days. Then it logs a warning and ends without
   it. The 8 days count for each row, so a sweep that is cut keeps what it gave up. An
   index is read before it is deleted, as nothing else names the images inside it. Any
   other failure, such as a `503` or a `401`, has no such limit. It does not keep the
   other tags and repositories, but after eight failures the sweep stops, as the
   registry itself is at fault. While only such an index or attachment holds the
   project, the next try comes after 10 minutes, then 30, then every hour;
9. once nothing above asks for a retry, and before the project is marked `DELETED`:
   what the portal keeps per project (`dropProjectRows`), such as sandbox API keys,
   load-balancer certificates, GitHub links, `server_egress_policies`, the
   `sandbox_safety` abuse rows, `dns_ownership` and `cloudIdempotency`. A table that
   cannot be cleaned does not keep the others, and the project stays
   `DELETE_IN_PROGRESS` until a later sweep has cleaned it;
10. the `project` doc is deleted.

A retrying pass leaves step 9 rows for the next sweep, so a project not yet delivered
as deleted keeps its records; step 8 runs on every pass until it succeeds.

A pass begins only when no provisioning or attach of the project runs any more
(the lock `project-attach:<id>`); until then it waits for the next sweep.

Before v0.20.0 step 9 came after `DELETED` and was not repeated, so a database failure could leave such rows of a
project that is gone. Nobody can use them through the portal. This lists the certificates, whose sealed private keys
matter most (run it with `psql` on the primary of the portal's database):

```sql
SELECT c.id, c.doc->>'projectId' AS project FROM lb_certificates c
WHERE c.doc->>'projectId' NOT LIKE 'lbc:%'
  AND NOT EXISTS (SELECT 1 FROM project p WHERE p.id = c.doc->>'projectId');
```

A row with the owner `lbc:<cluster id>` belongs to a Kubernetes cluster and never to a project. It is in use: keep the
`lbc:` line in the query. Do not use the query for other tables: some of them keep the project in another place, and it
would list rows of projects that still exist.

**Kept:** everything under "What a deletion keeps today" and the **Kept on purpose** list
above (function host labels, image pins, seed journal, provider incidents, settled holder
operations). The billing profile is untouched and is not deleted even if only this project
paid through it.

### Organization: `DELETE /admin-api/v1/organizations/{id}`

Deletes an organization with no projects. It does not cascade: projects (any
status, including one being deleted) are a refusal, not a teardown. This matches
both console and customer API today and avoids a single call tearing down many
projects.

**Preconditions and refusals**

| Order | Check | Answer |
|---|---|---|
| 1 | Route gate | `401` / `403`. |
| 2 | `id` names an `organization` document | `404 NOT_FOUND`. |
| 3 | No `project` has this `organizationId` (any status) | `409` code `ORGANIZATION_HAS_PROJECTS`, message `Organization still has N project(s). Delete them first.` |
| 4 | No per-organization SSO: no configured `org_identity_provider` (a draft, without a `protocol`, does not count) and no `org_sso_domain` row (pending or verified) for the organization | `409` code `ORGANIZATION_HAS_SSO`, message `Remove the organization's SSO configuration and domains first.` |

`org_sso_domain` is checked because removing SSO (`sso.Service.Delete`) leaves
verified domains claimed and a claim needs no provider. A verified domain left
pointing at a deleted organization would stay under the unique `verifiedDomain`
index and block every other organization from claiming it; releasing one is an
audited operator action (`OperatorReleaseDomain`, `DELETE
/admin/sso/domains/{domain}`), so the delete refuses rather than releases.

**Cascade** in one transaction holding the per-organization member lock
(`org-members:<id>`, see "Concurrency"): retire the alias of a draft provider and
delete the draft, delete `organizationInvite` rows for the organization, custom `roleDefinition` rows for the organization,
`organization_members` rows for the organization, then the `organization` doc.
`org_sso_retired_alias` rows stay (permanent fence, keyed by alias, not org).
Success answers `204 No Content` with an empty body (as member removal does).

**Kept:** the billing profile, its bills, cards, account credits and
transactions; `promotionCodeRedemption` rows (financial history; they reference
the organization id only); audit events; users (memberships go, users and their
logins stay); cloud resources are not involved because the organization has no
projects.

**Idempotency and refusals:** a repeat after success is `404`, the same as for
an unknown id. A refusal changes nothing. A failure in the transaction answers
`400` with "The organization could not be deleted. Send the request again."
(The Admin API's package-wide mapping of unexpected errors is `400`
`BAD_REQUEST`.) The console keeps its current `400` messages and its permission
(`admin:organization:delete`); it calls the same shared operation, so it gains
the invitation, role, domain refusal and SSO cleanup. The shared operation
writes no audit event itself; each surface keeps its own writer (see Audit).
The customer API's owner-only delete also calls it.

### Concurrency

Organization delete races with every writer that creates or moves a project
into the organization, and with every writer of an organization's child rows:

- Project creates read the organization exists, then insert: Admin API
  `projectCreate`, console `admin/projectmut.go` `projectCreate`, customer
  `project.Service.CreateProject`.
- Project moves change a project's `organizationId`: customer `PUT
  /project/{id}/organization` (`MoveToOrganization`), console `PUT
  /admin/project/{id}` (`projectUpdate`).
- Membership, role, invitation and SSO writers: `org.Repo.memberTx` already holds
  `org-members:<id>` for membership writes; `AddMemberJoined`, `saveInvite`,
  the customer-API role insert (`org.RoleService.Create`, `role_handler.go`)
  and console role creation (`organizationrole.go`) do not, and one of them
  could insert a row after the delete transaction's `DeleteMany`, leaving a
  member, role or invitation pointing at a deleted organization (accepting
  that invite then reads a missing organization).
- Per-organization SSO writers: `sso.Service.Draft` (it INSERTs an
  `org_identity_provider` row on `GET /organizations/{id}/sso`), `Put`
  (`SaveProvider`, via a `Draft`), `ClaimDomain` (`InsertClaim` into
  `org_sso_domain`) and `VerifyDomain` (`MarkVerified`). Each passes
  `org.Policy.RequirePermission` in `orgAdmin` before its write and then takes
  no `org-members:<id>` lock and checks no transaction for the organization's
  existence. A request that read the membership before the delete commits can
  therefore insert a provider or domain row after the delete transaction's
  checks and `DeleteMany`, leaving SSO rows pointing at a deleted organization,
  with a verified domain still held under the unique `verifiedDomain` index
  that blocks other organizations — the state refusal 4 exists to prevent.
  (`sso.Service.Delete` and `OperatorReleaseDomain` are removals; they only
  need the organization check not to fail after deleting the last rows, which
  the same lock gives.)

One lock key, the existing `org-members:<id>` (`db.LockXact`, taken by
`org.Repo.InOrganization`, several ids in sorted order), serializes all
of them: the organization delete transaction takes it around the count check,
the SSO/exists checks and the delete, and every create, move, membership
write, invite save, role insert and SSO writer takes it around the
organization-exists check and the write (or verifies the organization still
exists inside its own transaction). A create or move first makes the count
non-zero and the delete refuses; a delete first makes the organization
invisible and the create/move answers `404`; a member/invite/role/SSO write
first is removed by the delete's `DeleteMany` or, for SSO, detected by its
existence check so the delete refuses `409 ORGANIZATION_HAS_SSO`; a delete
first is refused by the write's existence check (`404`). `DeleteNow` and the
deletion job's status writes go through `SaveIfStatus` on the stored status, which
no longer writes the organization or the billing profile.

Project deletion against concurrent writes was **not** settled by the status
machine before v0.17. `project.CheckTransition` and `Deleting()` guard only the status
transitions and cloud writes (`refuseNewUsage`); `Service.Rename`, `AddMember`,
`RemoveMember`, `UpdateMemberRole` (`Repo.Save`), and console `projectUpdate`
/ `projectSetPublicNetworks` (`SetAndUnsetFields`) write name, memberships,
organizationId, billingProfileId and public networks without checking the
status. A project mid-deletion can therefore still be renamed, have members
changed, be moved to another organization or have its billing profile changed.
Since `Repo.Save` never writes `status`, this cannot cancel the teardown, but a
move out of an organization whose delete is in flight leaves a project whose
`organizationId` points at a deleted organization. The guards are listed under
"What changed": the `Deleting()` refusal (`409` "This project is being deleted") in
the project writes above, and the move paths take `org-members:<id>` for both the
source and target organization.

### Audit

Each accepted request writes one `ADMIN_AREA` / `PLATFORM` audit event, actor
the SigV4 key id or the bearer subject (the existing `logAdmin` in `adminapi.go`):
action `DELETE`, resource type `PROJECT` or `ORGANIZATION`, resource id and
display name (organization name). A repeat `202` writes none. The console's
`auditMiddleware` already writes one `DELETE` event for every 2xx
`/admin` `DELETE` (`audit_mw.go`), and the customer API writes its own
`CLIENT_AREA` event; the shared organization delete writes none of its own, so
each surface keeps exactly its one writer: the console keeps the middleware's
event (and its snapshot diff, if the handler records one — today it does not),
the customer API keeps its event, the Admin API uses `logAdmin`. If the console
handler is given an explicit event instead (to carry a name or a diff), it
calls `audit.NoEvent(r.Context())` so the middleware writes nothing and there
is still one event. The deletion job's own outcome stays in its log lines; a
`SYSTEM_JOB` event when the project doc is removed is optional and can follow
without changing the API.

## API shape

```
DELETE /admin-api/v1/projects/{id}
  202 { "data": { "id": "…", "name": "production", "status": "DELETE_IN_PROGRESS", … } }
  404 NOT_FOUND              unknown project id
  400 BAD_REQUEST            "The project could not be deleted. Send the request again."
  409 CONFLICT               status changed meanwhile
  409 PROJECT_DELETION_UNAVAILABLE   deletion job not running on this installation

DELETE /admin-api/v1/organizations/{id}
  204 (empty body)
  400 BAD_REQUEST            "The organization could not be deleted. Send the request again."
  404 NOT_FOUND              unknown organization id
  409 ORGANIZATION_HAS_PROJECTS  "Organization still has N project(s). Delete them first."
  409 ORGANIZATION_HAS_SSO       "Remove the organization's SSO configuration and domains first."
```

The error envelope stays `{"error":{"code","message"}}`; the three new codes are
strings in `code` like the existing ones. `Allow` on the two paths grows by
`DELETE` (the route-table test and docs/api.md's route table follow). Both
routes answer `200`/`202`/`204` only after the state is stored; neither performs
cloud I/O in the request.

## MCP tools

Two tools in the admin toolset (`internal/platform/mcp/tools_admin.go`), each
wrapping its Admin API route in-process:

- `delete_project` — `DELETE /admin-api/v1/projects/{id}`. Description: flags
  the project for immediate deletion; the deletion job tears its cloud resources
  down and removes it; poll `get_project` until it answers `404`; irreversible;
  the `409` when the deletion job is off. `DELETE` gives `destructiveHint: true`;
  annotate `idempotentHint: true` (a repeat while deleting is the same `202`).
- `delete_organization` — `DELETE /admin-api/v1/organizations/{id}`.
  Description: deletes an organization with no projects, SSO provider or SSO
  domains; refuses with `ORGANIZATION_HAS_PROJECTS` or `ORGANIZATION_HAS_SSO`; keeps billing profile and history; cannot be
  undone. `destructive: true`, idempotent hint `false` (a repeat is `404`).

`writeTools` in `tools_registry_test.go` gains both entries; `mcp-server.md`
lists both under the admin write tools.

## UI

The operator console already drives both operations through its own routes; no
new screens. Changes:

- `ProjectDetailPage.tsx` refreshes the list after a delete, so it shows the new status.
- `OrganizationDetailPage.tsx` keeps its dialog text and calls the shared
  organization delete; on `409`/`400` the existing error toast shows the server
  message.
- `ProjectDetailPage.tsx` keeps Schedule / Delete now; the Projects list shows
  projects in `SCHEDULED_FOR_DELETION` / `DELETE_IN_PROGRESS` with a Cancel
  action for the scheduled ones.
- The admin reference pages (`web/admin/src/docs/content/reference/organizations.md`,
  `projects.md`) gain "DELETE /admin-api/v1/…" sections mirroring the tables
  above; `docs/api.md` route groups and the delete paragraph name both routes.

## What changed

- Shared organization delete (members, invitations, roles, SSO provider and
  `org_sso_domain` refusal, transaction holding `org-members:<id>`, no audit
  event of its own) used by Admin API, console and customer API; the stale
  `TODO(audit)` comment in `organizationDelete` removed (the middleware already
  audits it, see Audit).
- One lock key `org-members:<id>` taken by organization delete, the three
  project create paths, the two project move paths, the membership, invite and
  role writers (`AddMemberJoined`, `saveInvite`, `org.RoleService.Create`,
  console role creation) and the SSO writers (`sso.Service.Draft`, `Put`,
  `ClaimDomain`, `VerifyDomain`, and the helper repo inserts/updates
  `InsertProvider`, `SaveProvider`, `InsertClaim`, `MarkVerified`); those
  writers also check the organization exists inside the transaction (for SSO,
  `Draft`'s insert in particular) so a write after a committed delete answers
  `404`.
- Project write guards: `Deleting()` refusal in `Service.Rename`, `AddMember`,
  `RemoveMember`, `UpdateMemberRole`, project invitation creation
  (`projectinvite` `invite`, `InviteToProject`, `createInvite`), and console
  `projectUpdate`, `projectSetPublicNetworks` (and the other `projectSet*` field
  writes) and the project manager's add, remove and invite.
- `TeardownProject` also removes `projectInvite`, `server_egress_policies`, the
  project's `sandbox_safety` abuse rows, `dns_ownership` and `cloudIdempotency` rows
  of the project (cascade steps 8 and 9 above: invites fail the pass, the other four
  run best-effort once the pass is `DELETED`). The real collection names are
  `projectInvite` (`projectinvite`), `server_egress_policies`
  (`serverEgressCollection`), `sandbox_safety` (`cmd/api/main.go`), `dns_ownership`
  and `cloudIdempotency` (`cmd/api/main.go`), not the `DNSOwnership` / `Idempotency`
  handler fields.

  - **Invites go through the outbox contract, not a bare `DeleteMany`.**
    `docs/architecture/c4/project-invite-outbox.md` ("Atomic cancellation and
    availability") and `docs/mail-outbox-safety-limits.md` ("Atomic PROJECT_INVITE
    producer") require every invite delete to hold the `project-invite-decisions-v1`
    advisory lock (`inviteDecisionLock`) and to cancel the persisted `outboxIds` of
    each durable invite with `CancelPendingTx` (at most `mailoutbox.MaxRecipients` per
    call) in the same transaction as the row delete; a failed cancel rolls the delete
    back. `deleteInvites` selected `email` + `projectId`; a project-wide delete
    is a branch with only `doc->>'projectId'=$1` in its keyset query, same
    `FOR UPDATE` 128-row pages, same `CancelPendingTx` loop. `projectinvite` imports
    `project`, so `TeardownProject` cannot call it: add an exported
    `projectinvite.Repo.DeleteForProject(ctx, projectID) error` that opens its own
    READ COMMITTED PRIMARY transaction, takes `inviteDecisionLock` and runs that
    branch. `projectinvite.Repo.Create` and `createDurableInvite` hold the same
    lock, so the lock serializes invite writers against the delete transaction: no
    invite insert can interleave inside the teardown's delete+cancel transaction,
    any invite created before it commits is scanned and removed with its queued
    mail cancelled, and (unlike a plain `DeleteMany` from teardown, which would
    race `Create` and delete a durable row without cancelling its mail: the sealed
    join-URL token would stay deliverable) nothing is deleted uncancelled. The
    lock does not stop a create ordered after the commit: that transaction would
    insert a fresh invite row for the project. Refusing it is the `Deleting()`
    guard in invite creation (`projectinvite` `invite` / `InviteToProject` /
    `createInvite`, the same guard as the other project writes below), and to be
    airtight against a project read that happened before the teardown committed,
    the invite create must re-read the project under `inviteDecisionLock` inside
    its own insert transaction and refuse a `Deleting()` project there (a
    `DELETE_IN_PROGRESS` project could otherwise still take an invite between
    the cleanup and the doc delete). Wire it in `cmd/api` as a teardown leg like the others (e.g.
    `projectH.SetInviteCleanup(projectinviteRepo.DeleteForProject)`), before the
    outcome is marked and included in the retry decision, so a failure leaves the
    project `DELETE_IN_PROGRESS` and the next sweep retries. A durable invite whose outbox row is already
    `accepted`, `UNKNOWN` or `DISPATCHING` is deleted with its row left unchanged
    (the contract: cancellation never clears those).
  - `server_egress_policies` and `server_network_speeds`: `DeleteMany({"projectId": p.ID})` in the same step as
    sandbox API keys and load-balancer certificates (after the pass is marked
    `DELETED`).
  - `sandbox_safety`: `DeleteMany({"_id": {"$regex": "^abuse:" + QuoteMeta(serviceId) + ":" +
    QuoteMeta(p.ID) + ":"}})` per attached sandbox provider, or one regex
    `^abuse:[^:]+:<projectId>:`; best-effort like `sbKeys`/`lbCerts`.
  - `dns_ownership` and `cloudIdempotency`: `DeleteMany({"projectId": p.ID})`.
  - Existing orphan rows from earlier deletions are harmless and left alone (invites
    answer `404`).
- `project.Service.DeleteNowIdempotent` (Admin API only) queues newly accepted
  deletions, resumes incomplete teardowns on request, and returns the stored project
  unchanged for work already due or clean teardowns awaiting document removal. What
  `DeleteNow` accepts is unchanged, so the customer API and the console keep their `400`;
  `cmd/api` wires `DeleteNowIdempotent` for the Admin API as it wires `DeleteNow` for
  the console.
- `project.Repo.Save` and `SaveIfStatus` no longer write `organizationId` and
  `billingProfileId`. `MoveIfStatus` writes both, for `MoveToOrganization` only;
  `ChangeBillingProfile` writes the profile, for the customer's billing profile change,
  on the condition that the stored `organizationId` is the one that was read.
- Deletion sweep: `Repo.ScheduledForDeletion` selects past-due deletions, including
  those left `DELETED`. `DeletionJob.deleteProject` removes a `DELETED` document
  only when `Repo.ResourcesLeft` counts none, and resumes older incomplete teardowns
  without charging them again. A failed document removal is retried on the next sweep.
- Admin API: `DELETE` routes in `organizations.go` and `projects.go`;
  `errNoDeletionJob` mapped to `409 PROJECT_DELETION_UNAVAILABLE`.
- Tests whose `Allow` lists change: `adminapi_test.go`
  (`TestMethodNotAllowedNamesTheRouteTablesMethods`, the `DELETE /organizations/x`
  row at `TestUnknownRouteAnswersTheErrorEnvelope`, `TestRoutes_registerAndMatch`);
  the route table for `DELETE /projects/{id}` is `GET, DELETE` (not `GET, POST`).

## Migration

No schema or index migration is required. Retry bookkeeping is added to a
project document when needed. The sweep can resume an older `DELETED` project
with a deletion schedule and resources on record; if it has none, the sweep
finishes removing the document. An installation with the scheduler off still
answers `409` on project delete as it does on the console delete-now.

## Tests

- Unit, no database (`go test ./...` in `go-test`): `internal/platform/adminapi`
  route tests only — routes registered, `Allow` lists (`TestMethodNotAllowedNamesTheRouteTablesMethods`
  covers the new `DELETE` rows automatically), `TestUnknownRouteAnswersTheErrorEnvelope`,
  `TestRoutes_registerAndMatch`; MCP registry entries and `TestMCPToolRoutesExist`;
  `internal/platform/project` `TestDeleteNowRefusedWithoutDeletionJob`-style status
  checks that hold no DB.
- Database-backed tests, all in `test/integration` (build tag `integration`, real
  PostgreSQL via `freshPG`, run by the `go-integration` job's
  `go test -tags=integration ./test/integration/... ./cmd/api/...` — see
  `.github/workflows/test.yml:148`). Nothing here goes in a plain unit file of
  `internal/platform/org` or `internal/platform/adminapi`: those packages hold no
  integration-tagged tests. `internal/platform/project` does hold
  integration-tagged tests, and the `go-platform` job runs all of them
  (`docs/ci-release.md`, "The Go test jobs").
  - `adminapi_project_delete_test.go`:
    - Admin API behaviour: unknown ids `404`; scheduler off `409
      PROJECT_DELETION_UNAVAILABLE` with nothing written; each status row of the
      project table (first `202`, repeat `202` without a second audit event, stranded
      `DELETE_IN_PROGRESS` without a schedule, `DELETED` returning `202` with no
      write); audit event shape; `DeleteNowIdempotent` idempotent on
      `DELETE_IN_PROGRESS` with a schedule and on `DELETED`, and `DeleteNow`
      unchanged (the four pinned tests in `project_status_test.go`,
      `project_status_member_test.go`, `admin_project_delete_test.go` still see
      `400`).
    - End to end through `DeletionJob.ExecuteAll` with a fake charger and deleter
      (charged, torn down, doc gone, `404` after, bills kept; a doc-delete failure
      once leaves `DELETED`, the next sweep removes it, then `404` and organization
      delete succeeds); `ScheduledForDeletion` selects a past-due `DELETED` row and
      `deleteProject` on it only removes the doc.
    - A `DELETED` project with resources on record is kept by the sweep, and a
      `DELETE` starts another teardown; a stale project write does not undo a move.
    - Guards: `Deleting()` refuses `Rename`, the membership writes and the console
      project writes.
  - `adminapi_organization_delete_test.go`: organization delete over the Admin API
    (`404`, `409 ORGANIZATION_HAS_PROJECTS` including a project already
    `DELETE_IN_PROGRESS`, `409 ORGANIZATION_HAS_SSO` for a provider and for a domain
    claim with no provider, `204` and the deleted rows; audit event shape; console
    organization delete writes exactly one event, no duplicate from the middleware);
    the shared organization delete removes invitations, roles, members and the
    organization and nothing on a refusal; concurrent SSO provider insert or domain
    claim against the delete transaction leaves no SSO row and the claim answers
    `404`; project present → delete project → organization delete; concurrent
    project create, a project moved into the organization and a membership/role/
    invite write vs organization delete under the lock (`org-members:<id>`);
    concurrent SSO writes (`Draft` via `GET /sso`, `Put`, `ClaimDomain`,
    `VerifyDomain`) vs organization delete leave no `org_identity_provider` or
    `org_sso_domain` row behind the deleted organization; a verified
    `org_sso_domain` with no provider refuses, after removal the organization
    deletes and another organization can claim the domain; console organization
    delete removes invitations/roles and audits once.
  - `project_delete_cleanup_test.go` (teardown, no cloud): a durable project invite
    (`deliveryMode: project-invite-outbox/v1`, `outboxIds` pointing at a pending
    `mail_outbox` row from `mailoutbox.Store.EnqueueInviteTx`) is deleted by the
    teardown with its outbox row cancelled in the same transaction, and the cancel
    path is taken under `project-invite-decisions-v1` (a concurrent
    `projectinvite.Repo.Create` / `InviteToProject` either lands before the delete
    and is removed with its mail cancelled, or is refused by the `Deleting()` guard
    re-read under the lock — it never leaves a new invite row behind); a durable
    invite whose outbox row is `accepted` is deleted with the row unchanged; a
    failing `CancelPendingTx` leaves both rows; teardown removes
    `server_egress_policies`, `server_network_speeds`, the project's `sandbox_safety` abuse rows,
    `dns_ownership` and `cloudIdempotency` rows and leaves `function_hosts`, the
    image pin tables and another project's rows; a retrying pass leaves step 9 rows
    for the next sweep, and an invite cleanup failure leaves the project
    `DELETE_IN_PROGRESS` with the invite and its outbox row intact.
- Script: `python3 .github/scripts/assemble_changelog.py check`.

## Lab drill

On a disposable project on a lab installation with the scheduler on:

1. Create a project with a running server, a bucket with an object, a
   database, a function and a sandbox; note its open bill items.
2. `DELETE /admin-api/v1/projects/{id}` → `202`, status
   `DELETE_IN_PROGRESS`; a second call → `202` and no second audit event;
   `GET` within the same minute still shows the project.
3. Within one sweep the server, versioned object, database namespace and
   function namespace are gone on the providers; the project answers `404`;
   the bill shows the final interval; `cloudResourceHistory` rows remain.
4. A project teardown made to fail once (provider unreachable) stays
   `DELETE_IN_PROGRESS` and the next sweep finishes it; `kill -9` of the API
   between sweeps does not strand it. A project left `DELETED` with its doc
   still present answers `202` on `DELETE` with no write, the next sweep
   removes the doc, `GET` then answers `404`, and its organization can be
   deleted. One left `DELETED` with a cloud resource on record stays, and `DELETE`
   sets it `DELETE_IN_PROGRESS` for another teardown.
5. With the scheduler off, `DELETE …/projects/{id}` → `409
   PROJECT_DELETION_UNAVAILABLE`, status unchanged.
6. Organization with one project → `409 ORGANIZATION_HAS_PROJECTS`; delete the
   project, wait for `404`, `DELETE /admin-api/v1/organizations/{id}` → `204`;
   members, roles and pending invitations are gone; billing profile and bills
   still read; a second delete and an unknown id → `404`.
7. Organization with per-organization SSO → `409 ORGANIZATION_HAS_SSO`; remove
   SSO in the console, then a verified domain claim with no provider still
   refuses `409`; with the domain released (console operator release) and the SSO
   page opened once more, which stores a draft, the
   delete succeeds, and another organization can claim and verify that domain.
8. Console: delete organization with a project shows its error; delete project
   through Schedule then Cancel brings it back; Delete now ends as in 2–3.

## Deliberate limits

- No organization cascade in the Admin API; a caller deletes each project and
  waits for `404` before the organization.
- No billing-profile delete through the Admin API; the profile and its history
  stay, and the console keeps its own guards.
- No scheduled (grace-window) or cancellable deletion through the Admin API;
  those stay console and customer-API actions on the same state machine.
- A removed project is `404`, not a tombstone `200`: the API does not keep a
  deleted-project record beyond bills, archive rows and audit events.
