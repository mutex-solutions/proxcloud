# C4: Code

Code-level views of the components where a mistake costs the most: tenant network
isolation, the VM firewall and public IPs, quota enforcement, and the billing
rating path. Each section lists the key functions with `file:line` (a snapshot,
see the [maintenance rule](README.md#maintenance-rule)), then explains the
invariants the code holds. Four sequence diagrams follow.

Status legend: [README.md](README.md). Everything on this page is **Implemented**.

## Access grants in project decisions

`project.Policy.decide` and `project.Service.canAccess` first ask `rbac.Decide`
without grants. Only a missing permission or visibility on a grantable key can
trigger `access.Store.Live`. It reads group membership and matching grants in
one PostgreSQL statement so that a group removal cannot mix with a later grant.
`Store.Places` preserves the original organization alongside each project and
server. A reader must compare that organization with the project's current one.

`rbac.Decide` checks role patterns before grants can confer visibility. A grant
adds only its own keys, for the current membership and exact resource scope,
until its end time. `project.Policy.facts` and `org.Policy.Facts` never include
grants. Both `MayGive` checks use these facts, as do project ownership, project
credentials and Vault. The [tenant boundaries](../../tenant-authorization-boundaries.md#access-grants)
describe the refusal and delegation rules.

## Managed Vault: private client (dormant)

`internal/cloud/vault` implements a subset of the OpenBao HTTP API. There is
no installed service, implicit project enable or default network traffic.

| Boundary | Invariant |
| --- | --- |
| `client.go`: `New`, `call` | The installation supplies the IP, DNS name, CA and client identity for private mTLS on 9445. No proxy, ambient credentials or redirects. Bounded responses and fixed errors keep URLs and upstream diagnostics out of errors. |
| `namespace.go`: `NewIntent`, `ReconcileNamespace`, `VerifyNamespace` | Persist the random path under the project lock before create. Reconcile a matching [OpenBao namespace](https://openbao.org/docs/api/system/namespaces/) at that exact path with project and service metadata; only not-found permits a POST to the same path. Once an ID is acknowledged, pin it and verify it before setup. |
| `kv.go`: `Namespace.Read`, `Write`, `Restore` | Only a verified namespace supplies the header. Data calls take their own child token. Every write includes CAS; restore copies a historical value conditional on the last observed current version. Only an explicit `Reveal` returns fields. |
| `engines.go`: `PrepareEngines` | Under the pending project's lock, recheck identity, inspect both [mounts](https://openbao.org/docs/api/system/mounts/), create only missing engines, then read back [KV v2](https://openbao.org/docs/api/secret/kv/kv-v2/) retention and CAS and the [Transit](https://openbao.org/docs/api/secret/transit/) no-upsert setting. Not a live drift repair. |
| `project/vault_binding.go`: `resolveVaultBinding` | A first enable persists a random generation before namespace creation. A retry reconciles the saved path, or verifies the saved ID if one is known. A failed readback does not authorize engine changes. Setup publishes the `ready` binding and its empty inventory in one transaction. A ready namespace gets `VerifyEngines` reads, never implicit repairs. |
| `project_policy.go`: `PrepareProjectPolicies`, `VerifyProjectPolicy` | Nine fixed child roles at setup, among them `pc-kv-cli-read` and `pc-kv-cli-write`. In a ready namespace only two may still be created: the first destroy request adds `pc-kv-admin` where it is missing. The first explicit Transit configuration or deletion request also prepares `pc-transit-manage` without widening the original create/rotate role. Any mismatch stops provisioning or issuance, including a wildcard grant, default policy, renewal or a changed ceiling (3600 seconds for the two CLI roles, 60 for the others). |
| `workload.go`, `workload_session.go` | A generated AppRole reads one validated KV leaf, not sibling names. Verify the exact ACL, RoleID, finite SecretID and credential metadata. Accept only a service token with that one policy and a five-minute ceiling. Deletion uses the credential accessor and verified role identity. |
| `transit.go`: `Key`, `CreateKey`, `RotateKey`, `SetMinDecryption`, `DeleteKey`, `Encrypt`, `Decrypt` | Reject missing or unsafe key flags. The caller serializes key changes and checks the expected latest version; this is not server-side CAS. Workloads send their own token only to the named operation. OpenBao handles all cryptography. |
| `snapshot.go`: `Snapshot`, `RestoreSnapshot` | The root-scoped private [Raft API](https://openbao.org/docs/api/system/storage/raft/) streams a bounded gzip response to a synchronous reader and requires clean EOF. Restore uses an explicit length, distinct temporary authority and no forced fallback. Transport success cannot prove recovery. |

`internal/platform/rbac` treats the `vault:` family as opt-in for custom roles.
Neither `*` nor `project:*` expands to it, including in delegation checks.
`sso.Service.GuardVault` requires the customer issuer, console client and SSO
scope and refuses expired rules on a failed refresh. It does not accept PATs,
project tokens, service accounts or operator clients. For a native session that
began with a sign-in, the expected client is `proxcloud-vault`.

`get_vault_metadata` is the only customer MCP tool for Vault. A private
in-process marker distinguishes it from generic dispatch. The route requires
the customer issuer, `proxcloud-mcp` client and audience, fresh SSO checks,
project visibility and both Vault read and cloud resource read. Direct REST
uses the existing console sign-in gate. Under the project and regional locks,
`WithVaultMetadata` checks the protected site and independent continuity head
before and after the portal inventory read. It never opens an OpenBao session,
calls the data plane or reconciles inventory. Missing or pending records fail
closed. The tool returns only four integers and discards error bodies. This
is a recorded count, not live verification of the cluster or an access grant.

`internal/platform/project/vault*.go` registers fixed project operations, not
a proxy. It accepts one attached service and one attached Proxmox location.
Both must match the project's region and the managed installation. A disabled
attachment can show a disabled overview, never a secret. `vault_runtime.go`
uses `VaultJobs.WithVaultAccess` (`WithVaultRead` for the requests in
`vaultReadOnly`) for the regional custody, audit, backup and journal gate
before obtaining a provisioner. Its callback encloses namespace
verification, quota, scoped login, operation and revocation. Missing evidence
blocks access. `POST /enable` needs Vault admin plus cloud manage, an existing
attachment, and independently measured storage headroom. `GET` reports
`canEnable` only with those checks, no existing inventory, and either no binding
or a pending binding in this project and location. If a pending binding has an
acknowledged ID, the overview verifies it read-only. It never creates or repairs
a namespace. `vault_overview.go` adds the rate, the last meter observation, the
snapshot time, the voters and, by right, the next login expiry and the verified
workload address. The deployment does
not supply an active provider or assume that headroom. Generic teardown has no
way to delete a namespace and stops on a remaining Vault resource.

`project/vault_removal.go` removes a Vault. `POST /remove`, or the teardown of a
project after its grace period and final charge, sets the binding to `removing`,
writes a tombstone with the binding and the inventory (`vault_removals`), revokes
the logins and drops the sessions in one transaction. `FinishVaultRemovals` ends
it under the project lock: a snapshot newer than the fence if the Vault held
data, a check of the exact namespace ID, a `delete_namespace` journal entry
through `WithVaultGrantChange`, the phase `deleting`, `Client.DeleteNamespace`
until OpenBao no longer has the path, then the end of binding and inventory. An
interrupted journal entry is resumed by `resumeRemoval`. An absent namespace is
accepted only in the phase `deleting`. Tombstones are kept. `confirmVaultLoss`
asks for the counts when a project's deletion starts. `MoveVaultOwner` changes
the owner of each binding and its logins in the transaction of an organization
move, blocks the logins and drops the sessions.

The API rechecks visibility, rights, suspension and attachments under the
`vault:<project>:<service>` advisory lock. The requests in `vaultReadOnly`, a
native login and a native read share it; every change drains them. A shared
request that meets a pending slot repairs it under `vault-repair:<id>`, and
`commitSession` counts and inserts under `vault-sessions:<id>`. A separate 20 requests/second bucket
applies per project and service **per replica**. The `vault_inventory` document
must already match the namespace ID and generated path. It contains names and
opaque IDs, not fields or plaintext. New names reserve slots before dispatch;
pending names still count against limits and require metadata reconciliation
after an uncertain write. Updates require CAS, restore requires both read and
write, and soft deletion does not release a slot. Rotation takes the same lock
and is limited to once an hour and 100 key versions, with no silent trim.

Only the management child role can set the minimum decryption version or
allow deletion. A confirmed delete saves the expected version in the pending
slot before enabling deletion, verifies the flag and version, then deletes.
On failure the client checks the key and restores deletion protection. Repair
uses a fresh checked child token and never repeats the delete. The slot stays
reserved until the key is verified safe or its absence is confirmed. Only
verified absence removes the key from quota and metered inventory.

`vaultAudit` writes intent synchronously before namespace verification and
outcome before releasing a response. Audit failure withholds values but cannot
undo an upstream write. Logs use a fixed label and status only. The private
edge permits one-version delete, undelete and destroy operations through the
typed client. Only the fixed KV admin role can destroy a version. Metadata
mutation is service-only: forget journals the stamped item identity, checks
it again before deleting metadata, and releases quota only after confirming
absence. Two fixed inventory queries refuse a nonempty mount before first
publication. Only the provisioner may delete a namespace, at its exact path.

`project/vault_access.go` adds `GET/POST /approles` and `POST /approles/{loginId}/revoke`
or `/replace`, plus `POST /approles/preview` for the generated ACL. Only an
interactive Vault admin can manage these grants. Creation also requires Vault
read and cloud API rights, plus Vault write for update or encrypt. A verified
grant journal must advance before the portal authorizes issuance or blocks a
login. Generated ACLs separate KV data, metadata LIST and named Transit
operations. Exact KV and Transit grants bind the opaque inventory ID; KV prefix
grants bind the directory. All grants bind the organization, transfer stamp,
last suspension and namespace generation. Native sessions must match the
current fixed grant. The list flags creators who are no longer members without
changing the grant. The
portal limits each binding to 20 outstanding logins. Only the login list reports
`canCreateApp`, after checking current rights, journal support, native ingress,
namespace, storage growth and spare login capacity. A false
result does not prevent cleanup. The portal stores the credential
accessor, never the SecretID. Success audit and activation share a transaction;
the SecretID is returned once. A failed or lost result requires inspection and
revocation, not replay. A replacement is a new login row with the same name and grant. The commit that activates it also shortens the expiry of the old row to
the chosen overlap (at most 24 hours) or blocks it, so every read of the old
credential stops by that time. Maintenance then removes its role and sessions.
The pair counts as one login. A Kubernetes login has no SecretID and refuses it.

`project/vault_cli.go` serves `POST /token` for an interactive session. It
issues an orphan token of the namespace role `pc-kv-cli-read` or
`pc-kv-cli-write` for at most one hour and never beyond the verified expiry of
the caller's access token (`httpx.RequestContext.SignInExpiry`). The human
session and the success audit commit together before the answer; otherwise the
token is revoked. `sessionRoom` allows a person five open tokens per binding.

A person can also sign in at the issuer. `project/vault_signin.go` answers the
address and `project/vault_signin_session.go` exchanges the result.
`Namespace.FinishSignIn` (`internal/cloud/vault/signin_session.go`) checks that
the mount still has the operator's issuer and client and passes on code, state
and nonce. OpenBao keeps the state in the mount of one namespace, for one use,
so the portal stores none. The token must have exactly the policy of its role,
and the claims that the role copied: subject, address, the `proxcloud_sso` proof
and, for a brokered account, `idp`. The portal then reads membership and rights
again and saves the same human session as `POST /token`, with the client
`proxcloud-vault`. `SetVaultGuard` accepts that client only where the context has
no portal request, and only while sign-in is configured.

A login of the kind `kubernetes` names one service account of a managed cluster
instead of a SecretID. Creation reads the cluster, namespace and account UIDs
(`readVaultWorkload`) before the regional lock and also requires cloud manage.
`Namespace.CreateApp` makes and verifies the same policy and role and issues no
SecretID, so the record has a role and no accessor. The login ID is the role
name and part of the audience. Limits, listing, revocation and every binding
check are those of the other logins. The AppRole login refuses this kind.
`VaultKubernetesLogin` finds the login by its ID and calls `reviewVaultWorkload`
under the project lock, before the regional one. `Namespace.LoginWorkload` then
makes a SecretID for one use within a minute and opens the session with it. The
session, audit and reads are those of an AppRole login.

`vaulteso.RenderLogin` builds an ESO `SecretStore` and `ExternalSecret` from
that verified login row and `spec.vault.host`, only
for a grant that reads one exact KV path (`AppPolicy.ReadsExactPath`). Only the creation response
includes the YAML, after activation and audit. Field names select what ESO
copies, not the policy. Rendering reads no KV values, stores no manifests and
writes nothing to Kubernetes. The operator installs ESO; the customer applies
the two objects and removes any retained Secret.

`vaultLogin.listView` computes `expiryWarningDays` on the authorized AppRole
list only. A current active grant must still match the project epoch, namespace
and committed inventory item. One server timestamp selects the shortest
applicable window (14 days or 24 hours). Refresh replaces the snapshot. No
reminder is added to the overview or MCP.
`project/vault_reminders.go` turns the same decision into mail, every hour:
`vaultRemindersDue` reads the portal database alone and answers one notice for
each login with a warning and each project member with `vault:admin`.
`mailoutbox.EnqueueVaultReminder` stores each notice once (kind
`vault-login-expiry/v1`), and `DeliverVaultReminders`, the only production
dispatch, asks `vaultReminderStands` right before each intent.

`project/vault_native.go` supplies the callbacks for an independently authenticated
edge. No AppRouter or MCP route accepts a workload login. All calls recheck
the attached project, site evidence, native edge witness and namespace. All but
a login or sign-in go through `withNativeSession`, which checks the token record. Login
also checks the live role, credential metadata and five-minute token ceiling.
`project/vault_sessions.go` stores a token digest, separate public ID, accessor,
expiry and exact binding for up to 100 native sessions per binding. App reads
check the login, credential and path identity. Human reads recheck the saved
membership, project epoch, rights ceiling and strict SSO context. Both forward
only the original tenant token. `VaultNativeChange` turns a client's KV write,
version deletion or Transit request into the console's `vaultRequest` and runs
`vaultQuota.execute` under the same project lock, rate, inventory and audit
action, for a person with the right to that action. Only the settlement of a new
secret uses the provisioner. Interactive Vault admins can list metadata and
block one session before retryable accessor cleanup. Blocking moves the row off
its token digest and portal expiry, so older replicas refuse it and cannot prune
its accessor. Session revocation does not
advance the regional journal; a restored namespace requires a new generation.
Missing native evidence or grant journal support never falls back to direct
access. The callbacks do not provide a public listener, arbitrary policies or
automatic rotation.

Loopback mTLS fixtures exercise the contract, not a deployed OpenBao version.

`platformlife.Store.WithVaultProvisioner` re-reads the installation, obtains
its workload client via the seed, and checks the recorded disk, seal and
active OpenBao cluster before posting to the fixed AppRole login path.
The portal mTLS key and provisioner AppRole are separately blob-sealed to
this workload. TLS-only maintenance need not decrypt the AppRole. A verified
namespace may request one of eight fixed operation roles with a 60-second
ceiling and no default or identity policies. The operation token is an orphan:
OpenBao denies a project namespace token that carries the identity of a login
in the root namespace. Both child and parent tokens
are revoked when their callbacks finish. The exceptions are the two CLI roles:
their ceiling is 3600 seconds and their token outlives the callback on purpose,
as `project/vault_cli.go` hands it to the caller. A lost issuance response still
depends on the configured role's hard TTL. These are credential checks,
not a substitute for custody, current backup, quota or project authorization.

The [private Vault chart](../../../deploy/charts/proxcloud-vault/README.md)
renders only on explicit enable. `templates/_edge.tpl` admits the client's
method/path shapes on private mTLS port 9445, selecting only an active voter.
`server.yaml` uses an installation-specific retained Raft claim, a read-only
seal mount and, only during bootstrap, a separate initialization file. Cilium
restricts single-voter ingress to the edge and egress to cluster DNS. A
three-voter render adds fixed-ordinal singleton StatefulSets in stages,
separate claim identities, peer-only `8200/8201`, a quorum PDB and two private
edges. Both voter and edge scheduling require separate hostnames and separate
Proxmox hosts (the zone label) within each role. This is a render boundary, not a live topology switch: the retained
single-voter workload identity cannot authorize three claims.
`platformlife/vault_members.go` has the names of these objects, compared with
the rendered chart in a test, and the record of each member's disk.
`platformlife/vault_ha.go` starts the second and third voter in the phase
`joining_voters` and restarts three voters after a chart change
(`VaultJobs.RestartVoters`, admin `vault/voters/restart`).
`platformlife/vault_renew.go` signs new private certificates with the kept
authorities, seals what is bound to the portal's one again in the same commit
and restarts the edge and the voters the same way (`VaultJobs.RenewCertificates`,
admin `vault/certificates/renew`). `readVaultVoters` joins
the Raft configuration, the autopilot health and the pod of each voter; every
change waits until all recorded voters pass it. `peerDisk` gets and checks a
voter's disk before the stage that starts it is rendered. No public
listener, BOM selection, automatic initialization or proven HA is implied.

`internal/server/vault_native.go` is a separate, optional TLS 1.3 listener,
not a route under the app, MCP, management or CSI handlers. The edge client
certificate must have exactly one installation URI SAN and match the recorded
SHA-256 leaf fingerprint. `nativeRoute` names the closed list of requests, the
same as the rules of the edge's `files/native.cfg`; a test replays the requests
of the pinned OpenBao clients through both. Each goes to a typed project
operation. Reads and changes use the caller's token at Vault. The portal itself answers
token lookup, capabilities, the mount and directory names, from its session
record and inventory. The raw request never becomes an upstream URL.
`vault_native_ui.go` serves the browser console of OpenBao while
`VaultNativeRecord.UI` is set: static files that `Store.VaultUIAsset` reads
through the private edge with the portal's client certificate and no token, and
fixed answers for the console's requests before a sign-in. `EnrollVaultNative`
takes that choice together with a new bundle and renders it as `ui.enabled`, in
the server file and both edges. `Store.VaultUIReady` loads the page itself
before the customer console gets a link, because a voter serves it only after
its restart.
The separate edge Deployment has neither a private backend nor store or
provisioner credentials. `Store.EnrollVaultNative` holds the installation
and site locks while it issues a client leaf from the seed's dedicated CA,
creates an immutable workload Secret and checkpoints its returned UID and
leaf pin. Only after the pinned Application syncs can the operator action
record the four stateless Argo CD object UIDs and admitted template digest.
Runs render the edge only after that checkpoint, because it cannot start
without the Secret. Enrollment and replacement patch only the verified
Application's native values with a resource-version precondition. `Store.VaultNativeReady` compares recorded UIDs,
rollout, exact portal-only HAProxy config and Cilium egress to live resources.
A changed service or missing lifecycle witness fails closed. This does not
replace the grant, session, custody, continuity or quota checks in the project.

`platformlife/vault_tls.go` stages the uploaded public keypair or the DNS-01
credential under the installation lock. It reserves an empty Secret, rechecks
namespace identity and conditions the write on UID and resource version. A
keyed fingerprint binds the live data to that Secret across a failed SQL
commit. `vault_acme.go` reserves the issuer, certificate and key names in the
original namespace with a validating admission policy. The chart's `tls.yaml` names the
solver Secret without carrying its value. Both sources feed a public TLS
Secret, separate from the immutable edge bundle. `EnrollVaultNative` copies it
there when `publicCertificateSecret` names it; a renewed source needs a new
bundle. Preflight checks the served leaf once an enrollment is recorded. The
optional `proxcloud-vault` client is provisioned by the realm job, not the
portal, using the customer `proxcloud-sso` scope. See
[Managed Vault public TLS](../../managed-vault-public-tls.md) for the external realm check.

`project/vault_signin.go` (`VaultNativeSignIn`) starts an OIDC sign-in for the
native endpoint; no route calls it yet. Under the project lock it reads the
organization's members, asks `rbac.Decide` who may have a CLI token, and
`cloud/vault/signin.go` writes the client configuration and one role with exactly
these subjects, reads both back and asks OpenBao for the address at the issuer. No
job keeps roles up to date: only the portal can start a sign-in. No subjects
remove the role, and a failed read refuses. The role also demands a verified email
address and the `proxcloud_sso` claim of the scope, which prove what OpenBao
cannot pass on. `platformlife.VaultSignIn` checks the portal's issuer, and
`RenderVault.SignInOrigin` opens the voters' egress to its host alone.

The portal chart's `api.vaultNative` opt-in mounts only the three named TLS
files and binds port 9446 on a separate ClusterIP Service or fixed private
LoadBalancer VIP. The load balancer preserves source IPs via
`externalTrafficPolicy: Local`. It adds no public route. Its NetworkPolicy
limits this port to explicit edge egress `/32`s;
operators must account for other additive policies and private routing. The
TLS peer must present a digital-signature, clientAuth-only leaf with no other
DNS/IP/email identities and exactly the installation URI SAN.

`internal/platformlife/vault.go` checks the optional BOM identity and wave,
and maps a non-secret `RenderVault` to Argo chart values and the private client
endpoint. `Spec.Vault` selects a component only when explicitly enabled and
present in the BOM. No shipped BOM includes it. Save, Check and the run gate
refuse activation: a pin alone cannot stand in for custody or backup readiness.
Older PUTs retain omitted Vault settings. Each portal source must be a single IPv4 host within the
store admin fence. The selected BOM counts 1,280 MiB for voter and edge on
each eligible system node, plus 128 MiB if `spec.vault.native` selects the
separate workload edge. Preparation checks both VIPs against live Services.
Only non-bootstrap renders of the completed topology include the workload
edge. Its ConfigMap name is derived from content, and the TLS bundle is
referenced by name; the verifier still checks both objects' recorded UIDs.
These are chart requests, not measured capacity or evidence that backups are
available.

`platformlife/vault_seal.go` prepares a 32-byte binary seal only for an
explicitly fresh installation checkpoint. `BlobKeys` authenticates the
installation, `vault-seal` purpose and generation. Only the generation ID
goes into status. `Store.Mutate` checks the pair before committing the
installation and sealed secret in the existing transaction. A retry must
open that generation; a missing half cannot authorize a replacement. No
runner generates it yet. Until recovery is supported, recorded Vault state
blocks changes, including a queued Remove with generic data deletion consent.
A chart-shaped Raft claim discovered in volume inventory also blocks Remove;
this is not a complete offline disk inventory or permission to adopt a disk.

The separate `vault/prepare` operator action is a fresh
preparation checkpoint for one or three voters. Under the installation lock it checks the installed
BOM pin, actual internal-store space, absence of a Vault namespace, Argo
Application and retained PVs, a free Service address and an eligible system
node. It commits intent and a new sealed generation before a create-only
namespace POST. Only the server's creation UID, confirmed by an independent
read, advances the phase to `namespace_prepared`. An ambiguous POST requires
operator reconciliation. Preparation does not allocate a PVC, install a seal
mount, initialize OpenBao, or publish a provider. In particular, knowing a
namespace name is not authority to send a key to its replacement.

The interactive admin `vault/prepare-claim` action calls
`Store.PrepareVaultRaftClaim` after synchronous intent audit. Only an exact
installation revision and namespace operation/UID can journal a POST for the
PVC of each voter. Exact admitted spec, UID and revision must match on a second
read before `raft_claim_pending`. A stock WaitForFirstConsumer claim is not a
disk allocation; neither PVC discovery nor PV binding promotes a workload.
Before either intent, `vaultDiskPreflight` compares the saved system hosts
with `platformGroups` on the seed and the zones of workload Nodes. This covers
both workers still joining and those outliving their MachineDeployment.
`VaultClaimSpaceProblem` uses the CAPI credential to check that each local
boot store fits the whole claim with 15% left free. Incomplete observations
stop preparation. The check does not select a host or reserve capacity.
`vaultStdClass` also refuses a live `std` class that is not the stock one on
the saved boot store.
For an earlier `namespace_prepared` receipt only, `Store.Update` can restore
mismatched system placement to the live deployments. It checks the seal and
the full edit against an independent copy of the locked row. The generic
Apply and Remove guards remain in force.
See the [Raft claim boundary](../../managed-vault-raft-claim.md).

`platformlife/vault_custody.go` builds a binary OpenPGP recovery kit from the
authenticated seal, a break-glass AppRole and a random challenge. The library
encrypts to one public key after its full fingerprint matches the separately
confirmed fingerprint. A successful answer consumes the pending challenge and
returns a receipt bound to the installation, seal generation, recipient and
kit digest. Issuance checks the live pinned audit device, the exact break-glass
policy and AppRole and the selected SecretID. The evidence producer stores only
the challenge digest until confirmed; the protected receipt and challenge
consumption are one write. The receipt proves access to the decrypted kit,
not off-site storage or backup readiness.
`admin/platform_vault_operate.go` has the operator routes for it: the break-glass
login comes from the sealed bootstrap set, never from the request. The receipt,
the success audit and the removal of that login from the set are one commit.
`vault_status.go` derives the phase that the status and the Check show.

`platformlife/vault_bootstrap.go` makes what a new installation needs before
its first voter runs: a server authority for the voter and the private edge, a
separate client authority for the portal, their leaves, five AppRoles and the
two backup store keys. The set is sealed with `BlobKeys` under the
installation, seal generation and onboarding operation, so a retry gets the
same identities. `dropVaultBootstrap` keeps only the authorities (they sign
renewed leaves), the recovery login with what a recovery case made and, until
custody is confirmed, the break-glass login.
`vault.BootstrapRoles.SelfInit` renders `initialize.json` with the root
policies next to the client calls that need them.

`platformlife/vault_install.go` (`Store.ContinueVaultInstall`, admin
`vault/continue`) goes from the pending claim to an enrolled voter under the
platform-run lock, one committed phase at a time and without a platform run. It
applies only the Vault Application, checks the bound disk against the claim UID
(`vault_disk_binding.go`), and records `VaultWorkload` only after the voter
accepts the generated provisioner login and the evidence login reads the control
data, the last request of `SelfInit`. Then it removes the first-start file,
restarts the voter and requires the same cluster ID. Before it makes any key it
repeats `vaultDiskPreflight`. `vault_space.go` reads whether a system machine has
the CPU and memory for the voter, here and in both preparation steps. Of three
voters it starts the first this way and the others in `joining_voters`; `completeVault`
keeps logins, evidence and the provider closed until all three disks are recorded.
Then it enrolls the voter from the sealed set and ends in `awaiting_custody`:
`SaveVaultProvisioner` stores the portal's TLS identity and login,
`PrepareVaultBackupStore` makes the bucket and its two users, and
`PrepareSiteEvidence` writes the journal genesis. All three run on the lock
session of the call. The phase `enrolling` is committed only while the two store
users do not exist, so on a retry they are ours. Without the operator's
continuity scope the call waits and writes no genesis. The final commit reduces
the sealed set with `dropVaultBootstrap`.

`platformlife/vault_abandon.go` (`Store.AbandonVaultOnboarding`, admin
`vault/abandon`) takes back an onboarding that was never published. Under the
same lock it reads everything the onboarding can have left and stops at any
object it did not make, commits the phase `abandoning` (which closes
`recordedVault`), deletes the Application and the namespace by UID, and clears
the records only after Kubernetes and Proxmox both show that the disk is gone.
`clearVault` keeps the maintenance record, and with it the journal head, under
`<installation>/<cluster ID>`.

`platformlife/vault_remove.go` lets a platform Remove take the Vault along.
`WithdrawVault` (admin `vault/withdraw`) disables the published provider under the
exclusive site lock and notes the time on its row; `ReturnVaultProvider` in the
publisher undoes it. `vaultRemovable` is asked by `StartRun` and again by the stage
`remove-cluster`: a snapshot from after that time, with the current journal, was
exported, and the recovery kit is confirmed. `removeVault` then runs `vaultAbandon`
for the recorded voters before anything else of the platform is deleted, and only
with a seed and a platform cluster that answer. `sealCheckpoint.removes` allows a
run these two writes and no other. In the last one `Runner.VaultGone`
(`admin.PlatformVaultGone`, `project.EndVaultService`) marks the provider row as
`platformDataGoneAt`, turns the bindings into tombstones and detaches the projects.

`VaultMaintenanceClient` is a read-only integration for a **previously
witnessed** workload. It compares live Kubernetes namespace, claim, PV and
immutable seal Secret UIDs to the protected record; checks the CSI handle
and seal contents; and verifies the active cluster ID and server pin via
private mTLS `GET /v1/sys/health` before returning a maintenance client.
It does not generate or adopt identities on discovery; `vault_install.go`
writes the record. A staged provider preview is disabled both at the
provider and region, carries no credentials, and cannot be published through
generic provider creation or editing. It grants no tenant access.

The dedicated admin `vault/publish` and `vault/attach` POSTs require an
interactive operator, an exact confirmation and the revision read by that
operator. Attach also requires project-update permission and a matching
organization, enabled project and existing Proxmox location binding. The
regional evidence verifier holds the installation lock through the transaction
that records the PRIVATE provider ID or appends one reference. It must prove
custody, backup, growth and independent continuity. The installed BOM and
applied chart must agree. Neither route creates a customer namespace, and an
absent evidence implementation, chart pin or witness keeps both unavailable.

`platformlife/vault_backup.go` uses the pinned store address on the internal
TLS port 9444, with different write and verification principals. `Save` checks
the budget, WAL reserve and 15% free floor before every known-length part.
It returns a receipt only after reading the exact version back and matching
size, SHA-256 and sealed archive structure. No snapshot is written to disk or
the portal database. The caller must provide live space readings and verified
cluster identity. The maintenance job retains exact version ownership in the
protected portal record; the backup writer and reader have no delete authority.

`vault_restore.go` accepts only a protected snapshot receipt and the
controller's proof of an isolated target, distinct volume, matching pin,
generation and cluster, checked recovery kit and frozen source. It verifies
the exact object version before an ordinary restore and checks it again
while streaming. Once the pinned cluster is active, `vault_recovery_logins.go`
gives it new service SecretIDs through the recovery login, which can do only
that. With the new evidence login it checks the audit sink, reads the saved
synthetic KV version and decrypts the pre-snapshot Transit control. A failure
after dispatch is uncertain, never a retry signal.
`VaultFenceState.Next` requests owner review when both rollback sets may be
stale or the journal cannot be trusted. It does not re-enable access.

`vault_recovery_case.go` (admin `vault/recovery`) previews a recovery, opens the
case in the independent storage and then in the portal, and loads what a step
needs under the platform-run and site locks. `vault_recovery_target.go` is that
controller, one committed phase at a time: it deletes Argo CD's application and
the StatefulSet of every voter, waits until no pod uses a Vault claim, makes the
claims of the next `VaultWorkload.DataSlot`, starts an empty voter whose only login is
`vault.AppRole.RestoreInit`, and fills `VaultRestoreProof` from what it sees in
the same call. `RestoreVault` runs in the background of the admin request. After
an interruption `settle` asks the independent permit and the new voter what
happened. It deletes no claim.

`vault_recovery_cutover.go` goes on after the restore, still closed: `takeTarget`
restarts the voter without its first-start file. With three voters, `joinTarget`
then starts the other two through `vaultInstall.joinNext`, which the first setup
uses too, and keeps each one in the case. `record` commits the complete set as the
recorded workload, with the logins and evidence sealed again for that record and the old
disks in `RetainedDisks`. `settleProjects` brings the portal's journal head to the
independent one, calls `VaultJobs.CutoverProjects` and appends its entries against
the head of the open case (`vaultCaseContinuity`). `finish` takes a snapshot, and
`release` clears the case in the independent storage and then in the portal.
`abandon` ends a case whose old voter still runs. `project/vault_cutover.go` is
the project side: it gives each `vaultBindingRecord` a new `Generation`, deletes
its sessions, blocks its logins, applies recorded deletions again, and leaves a
binding in phase `review` unless the portal is proven and the namespace holds
exactly what the ledger says.
`project/vault_review.go` ends that phase: `vaultLedger.reconcile` compares the
restored items with the ledger, and `vaultProvider.review` shows the difference
and the members with Vault rights to an interactive administrator. A confirmation
carries the digest of that view and of the binding row, and moves phase and ledger
in one transaction. Unknown names stay in the ledger as quarantined, and
`vaultQuota.release` takes one out again.

`vault_journal.go` records a numbered, conditional S3 PUT in a separate
`fence/` prefix and settles a lost response by exact readback. The caller
must serialize updates and commit the returned journal head outside the
bucket. `WalkFence` checks links from genesis, sequence, ownership and the
protected head before accepting a history. Forget receipts compare project,
path digest, item ID and creation time, not a reused name. A digest does not
hide guessable labels. `vault_export.go` streams only the journal, sealed
snapshot and manifest, and returns size and SHA-256 only for a complete
bundle. This is neither immutable storage nor proof of an off-site copy.
`VaultJobs.Export` takes the store reader from the sealed runtime material and
does not need the voter; the receipt and its audit row are one commit.
`vault_export_source.go` gives an isolated restore the snapshot from an exported
copy when the operator mounts one, after it checked the receipt, the manifest,
the recorded snapshot and the journal chain through both heads. Without the
mount it reads the store.

`vault_jobs.go` and `vault_job_recovery.go` maintain the verified snapshot,
journal high-water mark, pending fence and completed export receipt in the
portal's `platformVaultJobs` collection, not in Vault, S3, the provider or
editable settings. Receipt writers serialize on `platform-run:<id>`. Recovery,
publication, journal and runtime changes then drain shared `vault-site:<id>`
readers with an exclusive lock. Transfers do not take the site lock. The
project and site locks share one pinned PostgreSQL session per request.
Requests use a separate pool of up to eight sessions per API pod so waiters
cannot exhaust the ordinary locks used by snapshots and other services. A lost
session cannot commit a receipt; a persisted attempt prevents immediate
transfer retry. Maintenance schedules the next copy one scan before six hours,
warns at six hours or after a failed attempt, and reports critical at twelve
hours or with no valid first copy.
The snapshot path leases a separate Bao snapshot token and measures the
owned single-store disk before each part. `vault_space.go` ties fresh kubelet
volume statistics to the installation's claim, CSI handle and bound PV. It
charges the entire filesystem against the Vault budget, including versions,
orphan parts and database data, and preserves a separate WAL margin and 15%
floor. Once it has selected a retention window, maintenance expires only
exact checkpointed versions and aged multipart uploads at reserved keys.
It checks for the last verified version before deleting an older version.
Expiry cannot touch `fence/` or run with an open recovery case. Growth also
checks the Raft disk. Distributed, missing or stale readings
do not establish space: a reading counts for five minutes, and the clock of the
node may be one minute ahead. These are conservative observations, not
reservations. `vault_gate.go` names the check that refuses a request
(`VaultGate`), logs it and carries the one that made growth false to the
callback; the caller then answers `vault.ErrNoNewData`.

`WithVaultAccess` and `WithVaultRegistrationEvidence` require current custody,
protected receipt and journal, pinned live cluster and audit, and re-read the
regional lock session before returning. A verified prior copy keeps reads
open during a transfer or backup warning. Growth requires a healthy backup
and live headroom; registration also requires no in-flight attempt.

`WithVaultRead` ([`vault_proof.go`](../../../internal/platformlife/vault_proof.go))
gives ordinary reads the same check once for at most 30 seconds, in the memory
of the serving process. The proof holds for one installation revision, journal
head, snapshot and custody. It carries the verified private client and the state
of the native edge, so a read does not inspect the cluster again. After 15 seconds
one background check replaces it, and that check reads only the journal entries
after the last verified head; every snapshot reads the whole journal. Each read
still compares the protected record and the independent head before and after its
call. A failed check withdraws the proof, and the next read runs the check itself.
[`vault_continuity.go`](../../../internal/platformlife/vault_continuity.go)
checks the exact head and advances it by compare-and-swap on a separate local
rollback domain. A replacement process retries its serving lock; a missing
scope never counts as genesis. This is not HA. See the
[operator procedure](../../vault-continuity.md). Regional recovery still requires
isolation and separately verified surviving history, replay or owner review.
No implemented path reopens a restored site; these builds keep access closed.

`WithVaultGrantChange` first validates current evidence and performs inert
preparation, then durably stages the intent, appends to the bucket only from the
exact independent head, verifies the append and advances the independent head
before the portal can change authorization or forget a KV item.
The journal intent remains closed until the idempotent mutation finishes and
the portal head is durably committed. Maintenance can resume an identical
pending login intent only to block the grant. It finishes a pending
`forget_item` through `finishPendingForget`: an item that is already absent only
frees its quota slot, and an item with another ID is never touched. Issuance saves the verified role
ID and accessor on a blocked login before the final admission checks. Discard
and revoke both checkpoint role deletion before dispatch. A retry can finish
the matching ACL after confirming the role is absent. An `authorized` login
without handles is an interrupted issuance: cleanup verifies its named role and
ACL before removing them or confirms both absent. `vaultRevocations`
runs every minute independently of snapshots, prioritizing the least recently
attempted rows. Blocked accessors survive portal expiry until OpenBao confirms
revocation or the verified hard token lifetime has elapsed.

A recovery case must be independently fenced before normal isolated restore,
whose posting state is written before its single POST. A later recovery head must match the independent witness and
extend the protected portal prefix. An interruption, unknown history or
even a successful restore leaves a terminal closed state, never automatic
retry or grant activation. `endRecovery` clears one case at an exact head.
`ReplaceRecovery`, called only by the
operator's command, is the one way to another attempt, on another disk.

`vault_retention.go` uses `EnsureInternalBucket` with the same pinned HTTP
transport for both limited accounts. The writer can put journal records and
snapshots and abort multipart uploads; the reader can list the one bucket,
read the journal and fetch specific snapshot versions. Neither policy grants
delete or lifecycle changes. `RetentionDays` admits one to seven whole days
of four copies plus two working slots; `Health` marks six-hour due and
twelve-hour critical thresholds. `expireVaultCaptures` runs before each capture
with the internal store's provisioner key.

## GitHub App and build state

`internal/githubapp` speaks to GitHub.com only. `Check` tests an App key and
the permission set for its purpose. `Exchange` uses the user token only to
discover the user, installations and repositories. An incomplete list is an
error, not a replacement grant. `Open` requests read access by repository ID,
checks the returned name and ID and keeps the expiring token in memory.
`Archive` returns a codeload URL without following the redirect.

`internal/platform/project/function_build_transition.go` models queueing,
supersession and handover. Only the named deployment can settle a build.
The attempt helpers require a caller that already matched the attempt.
These value transitions do not persist, dispatch or authorize builds.

## Sandbox runtime parity core (EE port)

**What / why:** add bounded phased startup, Ready-clock lifetime, shared environment
budgets, independent builder resources/diagnostic capture, trusted immutable imports
and optional pull-only warming without replacing ProxCloud's isolation/OCI/pin guards.

| Component / symbol | Boundary and invariant |
|---|---|
| `WaitReady`, `armStartup`, `pinRunningSince` | Per-phase read contexts + total/caller cap; finite provisional end; UID/RV durable Ready candidate then atomic billing-origin/runtime-TTL commit. Retry/flap cannot move the persisted origin; expired originals/replaced UIDs refuse. Billable RUNNING is not usable Ready. |
| `sandboxenv.Validate`, `ValidateRuntime`, `setSandboxIDEnv`, PID1 `runMode` | Caller256/32KiB/128KiB and merged Linux exec budget; reserved PROXCLOUD_/KUBERNETES_/authoritative sandbox ID; explicit serve args prevent image CMD selecting utility modes. |
| `BuildConfig.Resources`, `CaptureBuildLogs`, `CleanupBuild` | Independent builder pool/CPU/RAM/disk bounds, stable bounded stage prefixes + terminal tails/loss evidence including prepare-output; terminal cleanup uses UID preconditions, never deadlines/Unknown. OCI directory handoff and P2-A single-use proofs are preserved. |
| `Policy.Source`, `Destination`, `GuardTransport`, `StartImport` | Operator-only exact HTTPS origin/repository policy; current-project digest default, separate source/push/pull identities, exact registry endpoint grammar, no redirects/foreign layers/cross-repo mounts. Fixed digest-pinned trusted worker and distinct durable import proof before writes; no code execution/unpacking or build billing. |
| `PrepareImage`, `ReconcileWarming`, `WarmingAvailable` | OFF default; finite current-config intent/node/size/TTL/parallel caps, cancellation-aware local admission + CAS lease; protected operator runtime capability, read-only static pull-only process, observed node cache coverage, owned UID-fenced cleanup only. No CRI/image deletion or cold-start guarantee. |

Optional manifests and bundle markers are source artifacts only: no worker publication,
RBAC apply, node-label grant or runtime rollout is implied. Snapshot assembly/other
legacy writers remain separate registry-participation prerequisites; both physical
registry-delete paths remain HOLD. [Core adaptation and verification contract](../../sandbox-runtime-parity.md).

## Registry BUILD/template participation (P2-A)

**What / why:** custom builds now commit owned BASE+DEST pins before use/project
transactions, freeze one owner/spec nonce, and require a durable one-shot dispatch
proof. This closes BUILD admission races without claiming other writer coverage
or enabling either physical registry-delete path.

| Symbol | Boundary and invariant |
|---|---|
| `prepareBuild`, `acquireBuildPins` | PREPARING owner CAS; standalone PRIMARY pins before rendering/use, namespace→parent/current row revalidation of exact candidate/inherited settings. |
| `AuthorizeBuildDispatch`, `CancelUnusedDispatch`, `StartBuild` | Retained operation-PK dispatch authorization; opaque shared single-use/cancel bit; canceled unused proof permits exact known-no-effect cleanup, consumed/ambiguous proof never remints. Production constructors require proof before Apply. |
| `RecordBuildPod`, `ObserveBuildPod`, `ReleaseBuildTerminal` | Exact UID/operation/nonce/BASE/DEST; pending alias retained while pod can resolve it; monotonic terminal observations, no timeout/absence release. |
| `finishPinnedBuild`, `recoverPinnedBuild` | Persist TERMINAL_OBSERVED result before per-pin handoff; exact completed steps resume after old pod removal; SDK READY only after BASE cleanup/DEST durable owner binding. Failed owner CAS cannot poison current finished pins. |
| `mergeConcurrent`, trim/delete tombstones | Retain frozen operations/newly completed tags without undoing intentional READY tag edits; compact ID/generation tombstones survive receipt cleanup and reject even stale pre-prepare resurrection. Current retained From/Image refs conservatively HOLD parent binding cleanup; not durable provenance pin transfer. |
| `buildPinSDKStatus`, usable selection | SDK/console projections, default/explicit create and build-parent selection stay building/unusable until handoff finishes; legacy readiness remains unchanged. |

API startup ensures PRIMARY schema and wires BUILD participation only. Other
sandbox writers/catalog edits and legacy adoption remain separate prerequisites;
BOTH real manifest-delete entrypoints remain unconditional HOLD. No lease retry,
clear-UNKNOWN API, registry HTTP or live rollout claim. [Operator contract](../../registry-build-pins.md).

## Dormant registry reference pins and real-delete HOLD (PR1)

**What / why:** add a PRIMARY-only DB fencing core because finite registry scans
cannot exclude concurrent image acquisition, and DB epochs cannot fence a stale
HTTP DELETE. This is infrastructure only: no current writer integration, startup
DDL, registry effects or real-GC authorization is enabled.

| Component / symbol | Boundary and invariant |
|---|---|
| `registrypins.New`, `ParseRef`, `BeginPins` | Trusted Config canonical host only; exact project-template tag/digest, explicit project equality and current ENABLED/DISABLED project row. Short READ COMMITTED transaction locks host namespace → project → receipt rows. |
| `pgdoc.RejectInheritedTransaction` | Reject both owned and cross-DB inherited transactions before a durable fence; no context stripping, hidden nested commit or SQL transaction around network I/O. |
| `ObserveBinding`, `ReleaseBinding` | Full UUID/operation/project/owner/generation/ref/state/epoch CAS; independently observed binding UID + generation + digest. Immutable requested aliases can converge to one digest without losing separate owners. |
| `BeginPrune`, `MarkSending`, `PruneUnknown`, `SettleKnown` | Any unreleased repo pin blocks prune; active intent blocks all acquisitions. One durable send authorization, no TTL/replay/takeover/clear-UNKNOWN API; definitive outcome must exclude stale outstanding effects. Core performs no HTTP. |
| `PruneSandboxRegistryOlderThan`, `deleteProjectImages`, `deleteRepoImages` | Configured real deletion returns typed operator HOLD before registry I/O, including incomplete ON config; teardown remains incomplete. Off/dry-run previews and isolated low-level OCI client tests are preserved. |

Two independent real-PG pools, a both-waiters advisory-lock barrier and RR-default
pool regression verify admission, generation cleanup, UNKNOWN retention and CAS.
This is not complete race-free GC: all writer participation and legacy adoption
(PR2), then separately approved exact current-own scoped GC (PR3), remain required.
[Operator and next-PR contract](../../durable-registry-pins.md).

## Installer PVE registration connection boundary

**What / why:** stage 60 previously rendered only the primary `apiUrl` and a
single node's leaf fingerprint. The provider already supports HA `apiUrls` and
cluster-CA `caCert`; discarding or failing to reconcile these settings can strand
an installed site on one node or bypass the intended trust policy. This is a
bounded registration fix, not a new PVE transport or a site/management-HA rewrite.

| Component / symbol | Boundary and invariant |
|---|---|
| [Stage 60](../../../installer/playbooks/60-register.yml), `registered_pve_provider` | Read providers before rendering; require at most one matching name and a valid `CLOUD`/`proxmox` row. Revalidate the post-create read. A duplicate/colliding name cannot repurpose another provider's config. |
| [Filter `pve_connection`](../../../installer/filter_plugins/proxcloud.py) | Site `portal_api_urls` maps to `config.apiUrls`, public `cluster_ca` PEM to canonical `config.caCert`. Null/omitted preserves stored endpoints/trust; explicit `[]` clears only the URL list. No endpoint discovery or network validation. |
| Optional CA / legacy pin | Explicit CA is bounded certificate-only PEM, parsed offline before provider writes and sets `insecureTls: false` because the existing transport checks that bypass first. Fresh legacy registration still requires its pinned fingerprint; installed system-CA/leaf/CA settings are not silently changed. Never defaults to insecure true. |
| Stage-60 PUT / `applyServiceConnectionBody` | Compare the effective installer-owned overlay, send only its top-level config keys; the API merges them. No secret in PUT, no token rotation, no replay of the entire provider document. Other operator fields remain untouched; equal sequential retries skip the write. |
| Secret/log boundary | Connection selection, validation and config writes use `no_log`; validation errors do not include supplied URLs or PEM. Only the fresh creation reads the existing generated platform-token file. Tests use synthetic inputs and a public disposable CA, never a site's generated directory. |
| Existing `ExternalService.PVEConfig` → `pve.TLSConfigFor` | `apiUrl` + `apiUrls` feed failover; `caCert` feeds `CACert`. CA chain verification intentionally skips hostname checking for PVE IPs/VIPs; insecure mode still has priority. These runtime semantics are unchanged. |

The new inputs default to null; no existing site must adopt the new CA input to
keep working. Sequential no-op/create-retry/connection-only updates, foreign-name
refusal and log redaction are checked by the offline Ansible payload matrix in
[test_registration.py](../../../installer/tests/test_registration.py), also run by
the normal filter test entry point. This is not evidence of live TLS/failover,
clean install, disaster restore, concurrent installer CAS or management HA.
[Operator migration contract](../../install.md#proxmox-endpoints-and-cluster-ca-stage-60).

## Operator PVE incident observations

**Implemented, DB/audit only:** the state sampler issues one provider capture before
GETs and records even untrusted results. No SMTP dispatcher, recipient integration,
cloud remediation, cache mutation or billing-policy change is part of the observer.

| Symbol | Observation invariant |
|---|---|
| `pveincident.BeginCapture`, `Observe` | PRIMARY DB clock, provider-wide monotonic epoch and 60s admission; 2min TTL, three bad observations spanning 2min to open, two healthy spanning 60s to recover. Unknown/gaps reset streaks, never imply recovery. |
| `pve.ObserveNodes` | Same product token, its own `Sys.Audit` on `/` and on `/nodes/<node>` for every cluster member, proved before and after an equal `/nodes`/cluster membership census; nothing on `/access` (the documented grants). A privilege the token lacks is VISIBILITY_UNTRUSTED evidence, never MALFORMED. Explicit offline is permitted evidence; absence/403/partial/malformed/unreachable is not proof of DOWN. Independent of VM visibility. |
| `ServerSyncProvider.ObserveVerified` | Only an already verified current pool/config UUID may export exact platform server/project identities. Fresh GET-only protection reads are bracketed by unchanged inventory proof; no StampProtection/ReconcileProtection or guessed cached ownership. |
| `pveincident.classify`, transition | Fixed safe reason codes, honest unknown/malformed facts, initial replication syncing distinct from degraded. Missing previously known subjects also freeze aggregate visibility recovery. |
| Incident repository | Version-CAS state + append-only episode/event + synchronous `audit.Log` commit together; duplicate/stale epochs and parallel pods emit no duplicate transitions. Event records freeze evidence quality/completeness at transition time. Audit app timestamp is not the observation clock. |
| Admin incident reads | Existing `admin:service:read` AND `admin:cloud_resource:read` before existence lookup; provider-bound cursor, cap100, project filter before pagination. Affected DTO contains only platform server/project IDs, no tenant endpoint or foreign-resource details. |

An opaque digest of the stored encrypted PVE credential plus public connection identity
fences generations; the read service stamps it before decryption, and admission locks
and revalidates the current raw provider row in the same transaction. Same-token-ID
credential rotation rejects outstanding old captures; re-encryption conservatively
starts a new evidence window. Neither plaintext nor ciphertext is retained in incident
records or read DTOs. Shared protection health additionally requires positive current
shared-storage definitions and node availability for every attached disk/CD dependency;
a missing replication job on local ZFS is unknown, never shared healthy.
The sampler only covers enabled project scopes, so affected IDs are last positively
verified references and completeness is conservatively false. Historical unknown
subjects are retained, not silently retired by omission. Existing METERING_STALE
and 30min billing pause semantics are untouched. Shared-HA reserve/affinity remains
separate; fixture tests never power off a real node or call external mail.

## Primary durable native billing

**Why:** original billing cutoff, money mutation, retry ownership and accepted work must survive process crashes without relying on a broker ACK or lagging replica.

| Symbol | Primary invariant |
|---|---|
| `pgdoc.Connect`, `Tx`, `q` | Every new primary connection rejects recovery/read-only; raw transaction bridge and all Store SQL reject a different DB's context. |
| `durablejobs.EnqueueTx` | Same `pgdoc.WithTx` business transaction, fixed kinds, bounded immutable payload and unique kind/key; rollback has no accepted work. |
| `ClaimKinds`, `Renew`, `Retry`, `Complete` | DB-clock due/expiry, SKIP LOCKED; UUID owner + increasing epoch + unexpired CAS; post-row-lock fresh time check. Unsupported provider-mode jobs remain untouched. |
| `Worker.Run` | Bounded concurrency/poll, SQL-only handler deadline and cancellation; final expiry rolls back all effects, retry jitter/attempt bounds/dead letters. |
| `Cycle`, `WithChargeReceipt`, `ChargeBillingResources` | Frozen original cadence/cutoff, one existing profile money lock and joined whole-profile transaction across all services. Retained receipt prevents business-commit-before-ACK duplicate money/units; issued cycles never reopen. The closing pass never opens a bill: a gone bill of a cycle a pass inside it charged (it has a receipt) requires reconciliation, a cycle nothing charged has nothing to close and the pass succeeds. |
| `Engine.At`, `advanceWatermark`, `getTimeUnitsDiff` | Per-call original clock (no shared engine mutation), no accrual past cutoff/deletion or watermark rewind. Current cache/pricing are not historical snapshots, except the size of a container registry: its row remembers its sizes, so its line is rated at the one of the pass's cutoff (`BillingContext.At`, `RegistrySizes`). A resource that reports the start of its running interval (`ChargeFrom`) is counted from the later of the watermark and that start, so idle time between two intervals is not accrued. |
| `ChargeResource` | Units before a change of a resource's values (`Past`: a bucket, a container registry) that no charge has closed are charged at the values of that time, also at zero, before the rest at the values now. |
| `BillSendService.SetChargeBacklog` | Under primary profile money lock defer on original-cycle pending/running/dead jobs; a post-issuance late publish requires reconciliation instead of invoice mutation. |
| Admin durable status/replay | Existing primary RBAC first; history only may use read pool, always marked lag-tolerant. Replay validates fixed original payload and atomically writes operator audit; no arbitrary code/payload editing. |

```mermaid
sequenceDiagram
  participant P as Cron / operator producer
  participant D as PostgreSQL PRIMARY
  participant W as Bounded API worker
  participant H as Optional read-only history pool
  P->>D: EnqueueTx same business commit (original profile/unit/cutoff)
  W->>D: SKIP LOCKED claim UUID owner + epoch + DB lease
  W->>D: begin WithTx; lock job, verify owner/epoch/unexpired
  W->>D: profile money lock; retained receipt check
  W->>D: DB cache resolve; all service bill mutations + receipt
  W->>D: final unexpired owner/epoch ACK CAS; COMMIT
  Note over W,D: Error/expiry/cancel rolls back money + receipt + ACK
  W->>D: fenced bounded retry or visible dead letter
  P->>H: lag-tolerant status only, never claims/auth/finance
```

This is at-least-once execution with atomic native financial effects, NOT exactly-once SMTP/HTTP/cloud execution. External billing HTTP behavior remains separate with no native fallback. Mail/invite delivery remains best-effort; SSE stays pod-local. Schema/resource deployment and legacy queue drain/removal are separate rollout work. [Operator contract](../../durable-jobs.md).

## Durable savings reminder decisions (PR A + enqueue-only PR B)

**Implemented, producer opt-in only:** `PROXCLOUD_MAIL_REMINDER_OUTBOX_ENABLED=false`
by default. True requires the strict >=32-byte key and atomically queues savings-expiry
reminder decisions; it does **not** register production SMTP dispatch or enable other
notification families. Invoice/Collect, activation/dunning and invitations remain best-effort.

| Business symbol | Atomic boundary / why |
|---|---|
| `scheduleDurableReminder`, `queueReminder` | PRIMARY contract -> reminder locks; reread ACTIVE/current UTC expiry generation; deterministic schedule ID and selected window. Render one template snapshot, seal/enqueue and store queued/skipped markers in ONE owned transaction. Failure rolls all back. |
| `ReminderOutbox`, composition adapter | Narrow billing-owned DTO, no billing->mail dependency; sorted per-event recipient ordinals, no public email hashes. `PrepareTemplateSnapshot` does no SMTP and no second template read. |
| `MutateSavingsContract`, `WithSavingsContractMutation`, expiration | Client/admin local edits/delete join the same boundary. Expiry/status/profile changes cancel persisted non-dispatching IDs; admin no-op/render-only edits preserve future windows and frozen selections. |
| `CancelPendingTx` | Keyless capability always wired, even producer OFF. Same primary TX cancels pending/claimed/blocked, fences claim ownership; never cancels DISPATCHING/UNKNOWN/accepted/dead or mutates encrypted payload/attempt journal. |
| Legacy / OFF behavior | `sentAt` remains processed/no-resend evidence; `deliveryQueuedAt`/outbox IDs never mean delivered. Any durable history prevents OFF-mode random legacy rescheduling or direct SMTP fallback. No historical backfill. |

```mermaid
sequenceDiagram
  participant B as Opt-in savings reminder decision
  participant D as PostgreSQL PRIMARY
  participant M as Pure template preparation
  B->>D: WithTx contract lock, reread ACTIVE/endDate/generation
  B->>D: Lock deterministic reminder; choose tightest due window
  B->>M: Render one loaded template snapshot, no SMTP
  M-->>B: Sanitized draft or explicit suppression/error
  B->>D: EnqueueTx seals single-recipient envelopes
  B->>D: Save queued IDs/at + skipped markers; COMMIT together
  Note over B,D: Render/key/enqueue failure rolls back; queued is NOT sent
  B->>D: Cancel/extend/expire/admin change joins same locks + CancelPendingTx
  Note over B,D: Producer OFF retains cancellation; no durable-to-legacy SMTP fallback
```

| Symbol / component | Primary invariant |
|---|---|
| `mailoutbox.EnqueueTx` | Exact owning pgdoc transaction; fixed savings-reminder/v1 DTO, event/generation/window/opaque recipient identity, at most 20 single-recipient immutable envelopes; no hidden transaction. |
| `PrepareReminder`, `textcrypt.BlobKeys` | Stable MIME-safe From/To/subject/Date/Message-ID; max 1 MiB wire, no attachments; strict AEAD bytea with ID/kind/version/key-ID AAD, keyed plaintext fingerprint, retained key IDs and fail-closed missing/corrupt keys. |
| `Claim`, `Renew`, `BeginDispatch` | Primary DB-clock UUID/epoch leases; post-row-wait fresh clock plus final TTL after journal insert. Expired CLAIMED rescues, but intent commits before connect and expired DISPATCHING becomes UNKNOWN, never a retry candidate. |
| `DurableSMTP.Deliver` | Context dial + real socket deadlines/cancellation; mandatory TLS outside explicit literal-loopback test adapter; one RCPT; pre-EOD known-unsent vs possible-EOD UNKNOWN; DATA250 accepted even if QUIT fails. |
| `RecordOutcome`, attempt journal | Append-only attempt-specific receipts. Same UNKNOWN attempt may accept late definitive evidence; older attempt cannot update newer ownership. At most 8 intents, jitter, expiry=min(contract end, frozen decision+30 days). |
| Read-only admin status | Primary RBAC `admin:bill:read` before opaque IDs/state/reasons/counts/times; no recipient, body, subject, credential or raw SMTP error. No resend/edit/replay API or extra read pool. |

```mermaid
sequenceDiagram
  participant B as Opt-in savings reminder producer
  participant D as PostgreSQL PRIMARY
  participant W as Explicit local test dispatcher
  participant S as Loopback SMTP fake
  B->>D: EnqueueTx joins business commit, sealed immutable envelopes
  W->>D: T1 claim UUID owner + epoch + DB lease
  W->>D: T2 row lock, fresh TTL, authenticate payload, append intent
  W->>D: Final TTL CAS after journal write, COMMIT DISPATCHING
  Note over W,S: Network runs with NO SQL transaction
  W->>S: Frozen single-recipient MAIL / RCPT / DATA body
  W->>S: Separate end-of-DATA terminator
  S-->>W: DATA250 or definitive refusal or lost reply
  W->>D: T3 append typed receipt for SAME attempt
  Note over W,D: Lease/crash/ACK loss after intent becomes UNKNOWN, never redispatch
```

Relay acceptance is not inbox delivery and stable Message-ID does not provide exactly-once SMTP.
[Safety limits and local test evidence](../../mail-outbox-safety-limits.md).

## Cross-replica critical sections

| PostgreSQL lock | Scope and lifetime |
|---|---|
| `lock.ShedLock.HoldSection` | A renewable `HoldWork` lease. Worker firewall changes share a lease per Proxmox API address. RustFS policy and quota changes share one per admin endpoint across projects. On a disabled Ceph store, quota changes hold one per endpoint and bucket from the ownership and limit check through the write. Only a digest identifies the endpoint in the lock row. |
| `share-access-` | File share creates, including cluster datasets, and resizes hold the project's export lock from the quota check through the write of the allocated size. |
| `pve.Service.FirewallLock`, `LockImportUpload` | Separate leases for provider firewall writes, server groups, migration staging and rebuild admission. All uploads to one provider share the same lease and pending ISO check. VM ID allocation may proceed without a lease because Proxmox refuses collisions. |
| `sdn-apply`, `lbc-`, `lb-room-` | Project actions, provider sync, runner site preparation, tenant tests and installation steps pass the SDN lease context through staging and apply. Cluster convergence and release share a lease. State admission and capacity decisions hold the room lease through their database write. |
| `project.DeletionJob.ExecuteAll` | Scheduled and manual sweeps hold the `project-deletion-sweep` lease (`HoldWork`, 15 minutes) from before they list projects until the last teardown returns, even if the cron lease has expired or the database dropped its sessions. Losing the lease cancels the sweep. A project is claimed only with the deletion time that the sweep selected. |
| `message.SeedSystemTemplates` | Ensure the table first. `LockXact` holds a separate seed key from existence checks through commit, so session loss rolls back the inserts. |

Lease loss cancels the protected work, not a task already accepted by the provider. A nested lease also ends when its parent ends.
Before a subnet deletion is staged, rules granting access to its CIDR are removed, and the CIDR leaves the file share exports and
the network row they are made from (`revokeNetworkCIDRs`). The sync adds a CIDR to a row only when `ShedLock.HeldSince` says that
nobody held the SDN lease while it listed (`syncjob.networkRows`). Default and worker groups acquire their project alias
only after all initial rules are installed (`ensurePlatformGroup`). Appliance deletion checks the live balancer tag and creation stamp again after stop.
RustFS reserves an absent name in a project-specific Deny until the quota is installed; the final policy update grants access. A project purge
deletes a reserved bucket only when it is empty and no other project claims it, and otherwise fails and keeps the reservation.

## Holder operation fencing (R1)

**Why:** PVE tasks outlive HTTP cancellation and PostgreSQL session loss does not
stop a callback. Timeout-only changes made new-holder/carrier cleanup unsafe.

| Component / symbol | Responsibility and invariant |
|---|---|
| `lock.Leases` | Separate from scheduler ShedLock: UUID owner, retained monotonic epoch, DB clock; renew/check/release CAS only the unexpired acquisition. Row-lock wait is followed by a fresh clock check. `Acquire` is one try; one that fails keeps a place in `operationLeaseQueue` (5 seconds, renewed by each try), and an earlier live place on any replica goes first. `Leave` ends a wait. |
| `HolderOperationRepo.Begin` | Short transaction commits one unique, nonexpiring `DISPATCHING` intent per provider/project **before** POST. Lease expiry never admits a writer past pending work. No PVE I/O inside SQL transactions. |
| `beginHolders`, `holderTask`, `holderSync` | Renewable local session, cancel on lease loss; journal first, real UPID after response, no unknown cleanup/release. Known recovery never sends the operation again and returns refresh-required409. |
| `takeBackHolder`, `holderTakenBack`, `SetLiveConfig` | A task that has ended while its own change is still pending in Proxmox (a running guest did not take it): `revert` of that slot, bound to the recorded UUID, disk and config digest, then the readback and `FAILED`. Runs in the request and in recovery. A network card write has the same rule without a journal row; its conflict is `ErrTakenBack`, after which an attach gives its new address back (`pveDetachPublicNIC`). |
| `holderIdentity`, `holderEffect` | Exact node/pool/SMBIOS UUID and disk/config effect readback after stopped task; create UUID is sent in first POST. Delete binds stopped qmdestroy to the original VMID and positively authorized pool absence;403 alone is not absence. |
| `WaitTaskBounded` | Additive typed observation:5minute holder config/power,15minute carrier migration,60second settlement. Timeout/403/404 means uncertain, never task termination or destructive compensation. Generic heavy-operation WaitTask unchanged. |
| `RetireServer`, `DeleteServer`, `DeleteProjectBackups`, `TeardownProjectPool` | Same fence before delete precursors; nested helpers retain the session. Protection tag/HA/replication mutations in this path use dispatch intent adapters. Legacy blank VM auto-destruction disabled when durability is wired. |
| `CheckServerDeleteBackups`, `RetireServerWithoutBackupPurge` | Under rebuild admission, prove the bound VM, store backing, visibility and absence of owned archives. The guarded path never invokes archive deletion. On keep, recheck the disk roles before protection removal and before each move; the final destroy still requires the original boot disk and no data disks. |
| `GuardedVolumeWrite`, `MarkGuardedVolume`, `FollowGuardedVolume` | Check the holder lease in the row transaction. Bind the mark to the original carrier and follow only this request's observed move without replacing a destination row. Task settlement and row follow are separate; unresolved marks require investigation. |
| Admin holder status / poll | Admin-only evidence read, exact operation ID for recovery, which can only take back a pending change. No force-clear API. |
| `SettleHolderOperation`, `SettleDeadMoves` | The services sync, before it lists: observe the project's open operation once its task has ended, then end legacy move marks past `MoveKeepFor`. The second needs the holder lease, no open operation, all nodes online and no running task on the source VM or a holder. A row follows its disk only along moves the journal settled as `SUCCEEDED`. The only PVE mutation is `takeBackHolder`. |
| `holderWhereNow` | Recovery only, after the recorded task has ended: read the VMs of the operation on the nodes where the project's pool lists them, as HA may have restarted one elsewhere. UUID and disk comparisons are unchanged. Deletes and migrations keep their recorded nodes. |
| `settleUnstarted` | A row without a UPID settles as `REFUSED` only when it is at least 15 minutes old, the node runs no task for the VM, and the VMs read back with their identity and exactly the recorded disks. A changed disk stays held. |

```mermaid
sequenceDiagram
  participant W as API worker
  participant D as PostgreSQL
  participant P as PVE
  W->>D: acquire UUID owner + epoch lease (DB clock)
  W->>P: positive node UUID / pool / disk read
  W->>D: short transaction: lease check + DISPATCHING intent, commit
  W->>P: mutation POST (PVE accepts no fencing token)
  P-->>W: real UPID or lost response
  W->>D: append actual UPID, if known
  loop bounded observation; independent renewable lease
    W->>P: poll known UPID only
    W->>D: CAS renew same unexpired acquisition
  end
  W->>P: stopped + fresh owned node identity/effect readback
  W->>D: CAS settle exactly once; release lease
  Note over W,D: Lost response/save/status/lease => pending survives TTL; no cleanup
```

The nonexpiring intent closes the check/POST successor gap. It does not make PVE
exactly once, serialize external administrators or turn a TTL into proof. An operation
without a UPID that changed a disk stays held for an operator. See the
[operator contract and test evidence](../../holder-operation-fencing.md).

## VM-family inventory and orphan address proof

**Why:** VM and pool lists are visibility-filtered too. A successful partial page,
a post-purge403 or an allocation older than two minutes cannot authorize cache
retirement or address reuse. The read/proof boundary is shared by full and sampled
SERVER, VOLUME and IMAGE providers; ordinary known refreshes do not need global read.

| Component | Safety boundary |
|---|---|
| `readVMInventory`, `VerifyInventory` | Same configured credential; strict positive pool membership, current/merged configuration, UUID, pending state, schema and online node. Verify the whole type/project scope before any update, insert or retirement; one unknown preserves exact rows/timestamps/history. |
| `vmGone`, `completeNodes` | Retirement of a row whose VM left the project pool additionally needs the VMID free in the whole cluster (`GET /cluster/nextid?vmid=`, answered from the cluster's guest list whatever the token may audit; only a 2xx that carries the asked id counts) or held by a VM the token reads under another SMBIOS UUID, self `Sys.Audit` on `/`, independent cluster membership/quorum and stable bracketed VM/config/pool reads, with the VMID asked again after them. A held VMID keeps the row. No ACL tree, no alternate seed/root reader, no automatic grants. |
| `completeVMVisibility` | The address release only: self `Sys.Audit` on `/access`, full ACL tree including every restrictive shadow, propagated VM/node visibility. The documented grants do not have it, so on them an address is never released automatically. |
| Pure inventory projections | Config-derived addresses, strict snapshots/protection and detached disk sizes cannot turn null/403/filtered omission into zero. No HA/tag writes during `List`; protection healing runs only after successful project reconciliation and a fresh proof. |
| `DeleteAndArchiveIfUnchanged` | Existing whole-row lock/CAS plus an optional `History.SourceSnapshotHash` receipt in the same transaction. Native/legacy histories lack the receipt and cannot authorize automatic IP cleanup. |
| `ProveVMAndAddressUnused`, `ReleaseIfUnchanged` | After SERVER/IMAGE success, fresh complete absence and global current/pending VM/template address reference checks precede a short allocation-lock/row-lock transaction. Match exact allocation ID + whole JSON and archived whole-server receipt; a new cache generation or reallocated IP wins. Never bulk `ReleaseNIC`. |
| `ReleaseServerBefore`, `ReleaseGone` | The portal destroyed the VM, so its allocations from before the destroy need no absence proof. They are marked `vmGone` first and then released. A release that fails is repeated by the minute sample, and by the next gateway create of the network, for exactly the allocation that was marked. A marked row keeps the address reserved, but it is no address of a server any more (`ForServer`, `MemberAddrs`) and has no FLOATING_IP row: Proxmox gives the VMID again. A mark that is written late goes by `createdAt`, and `resume` renews that when an attach goes on with an unplugged allocation. An allocation that an app has on record (`appHolds`) is neither marked nor released here: the app's delete frees it. |

**Deliberate availability limits:** real out-of-portal absence under a narrow pool
credential (commonly403 after purge) retains cache and emits repair warnings. An
empty no-op resource type needs no extra privilege. UUID reuse, `BeforeRow`, no
original cache receipt, unresolved seed/holder/move intent, LXC or **any other guest
NIC** retains IPs: declarative configuration cannot prove a static guest is not
using a copied address. Operators must reconcile those allocations explicitly.
This is not a distributed PVE CAS; external administrators can race finite read
proofs. [Repair procedure and focused local evidence](../../vm-inventory-safety.md).

## Volume growth capacity and snapshot retype preflight

**Why:** a cached quota delta is not live storage capacity, and PVE cannot remove
an old retyped disk while VM snapshots reference it. Refuse before starting work,
not after leaving a moving mark or stopping a server.

| Symbol | Invariant |
|---|---|
| `ExtendVolume`, `diskSizeBytes`, `volumeTargetBytes` | Required provider headroom; bounded positive integer GiB target and exact live byte size. Current=1 config agrees with current=0 and has no pending edits/lock. Missing, malformed or overflowing sizes refuse409, never zero/full-target guesses. |
| `checkVolumeGrowth` | Same provider token reads the disk's storage definition and node capacity. Active images storage, present bounded total/used metrics and only `target-current` bytes through `StorageHasRoom`; shared/thin storage keeps the existing conservative headroom policy. No cached size, read replica, root fallback or tenant headroom override. |
| `ResizeServer` | A flavor with another GPU model or count is refused before anything changes. Root growth joins the project holder session and uses `ExtendVolume` before power/flavor writes. A smaller/equal flavor retains the live disk; growth failure propagates instead of silently changing the flavor. |
| `PlanRebuild`, `ResumeRebuild` | Admission queues the job and journal together. Each mutation is preceded by a fenced checkpoint; a new claim observes the task, VM identity, disk slot and donor before resuming or restoring. Both config digests fence the move. The donor drive's temporary serial and the target's pre-move disk inventory identify the replacement after a rename. The old boot disk remains until the replacement is installed and is seen running right before the delete. Before the detach a rebuild gives up without touching disk or boot order. `Reseed` writes the new instance-id, and the old one again on a rollback (`SeedArtifactRepo.LockedBy`, `SettleSeed`). The worker checks QEMU, active tasks, and both the requested and applied HA stop for this VM before disk and seed changes and through cleanup if seed restoration fails. It records the disk and seed CD together and rechecks them before starting; an unrecognized seed cannot prove rollback. Audit and the journal's removal commit with the job acknowledgement. |
| `CheckRetypeVolumeSnapshots`, `checkRetypeSnapshots` | API checks before `MarkMoving`; service repeats under `beginHolders` before the move intent/POST. Ignore only the `current` pseudo-entry, reject ANY real VM snapshot. Null/malformed/permission-failed inventory is unknown409, not snapshot-free evidence. |

```mermaid
sequenceDiagram
  participant A as Volume / resize API
  participant D as PostgreSQL PRIMARY
  participant P as Same-token PVE client
  A->>P: RETYPE snapshot preflight, before MarkMoving
  Note over A,P: Real snapshot or unknown inventory =>409, no moving mark
  A->>D: Existing renewable project holder lease
  A->>P: EXTEND current/pending disk + exact storage/node capacity
  A->>P: RETYPE authoritative snapshot recheck
  Note over A,P: Refusal =>409 before mutation intent/backend write
  A->>D: Existing R1 durable mutation intent, commit
  A->>P: Resize PUT or delete=1 MoveDisk POST
  A->>P: Existing UPID observation + identity/effect verification
  A->>D: Existing fenced settlement
```

Operators: restore the configured token's VM/config/pending/snapshot and storage
inventory visibility when a verification fails; never bypass it with an operator
credential. For retype, explicitly decide whether to retain/delete snapshots in
the server snapshot UI first; the portal never deletes snapshots or forces a move.
An immediate snapshot refusal returns409 without a moving state. External trusted
PVE administrators and changing cluster capacity are not serialized by this lease:
these are conservative admission checks, **not** reserved storage or atomic
external snapshot/mutation transactions. Create/rebuild/full-copy paths and heavy
move budgets are unchanged. Focused fake-wire tests cover refusal-before-intent,
exact byte deltas and root power/config ordering; PostgreSQL retype row-follow tests
retain the existing cancellation/mark-clear behavior.

## C4.0 Permission-filtered network inventory and file-share ownership

**Why:** PVE's SDN list is permission-filtered: `200 []` can mean that the configured
portal token lost visibility, not that all tenant networks were deleted. Archiving
those rows also removes their CIDRs from the next NAS export reconcile. Partial
lists and omitted subnet details have the same failure mode.

| Symbol | Location | Safety boundary |
|---|---|---|
| `InventoryVerifier`, `Reconcile` | `internal/cloud/providers/providers.go` | Optional scoped proof after listing and before **any** cache write. Failed proof leaves all rows unchanged. The vanished scan only archives row versions included in the proof. |
| `NetworkSyncProvider.VerifyInventory` | `internal/cloud/pve/inventory.go` | Same configured token, effective permissions (no `userid`), namespace + zone + exact cached/listed vnet paths. Requires `SDN.Audit` **or** `SDN.Allocate`; a broad grant alone cannot override a narrower `NoAccess`. |
| `GetSDNVnet`, `GetSDNSubnet`, `verifyGlobalSDNVisibility` | `internal/cloud/pve/sdn.go`, `inventory.go` | Revalidate omitted vnets/subnets even in a nonempty list. Actual PVE9 returns the same exact target-specific400 for missing and hidden objects, so absence also requires complete stable ACL visibility: self `Sys.Audit` on `/access`, full ACL snapshots and propagated SDN rights at every SDN shadow boundary. Exact old-path rights alone cannot exclude a move into a hidden zone. A live same-owner omission fails; a positive foreign alias retires only the old project's row. No broad500 substring matching. |
| `NetworkSyncProvider.List` | `internal/cloud/pve/network.go` | Ownership-alias tenant filter remains mandatory. A failed subnet read is an error, never an empty replacement for cached CIDRs. |
| `Job.detectProxmoxCapabilities`, `syncProxmoxService`, `reconcileSandboxWorkers` | `internal/cloud/syncjob/job.go`, `sandboxfw.go` | One project's failed proof stops that project's later types, isolation and cleanup, the provider's seed sweep and the sandbox pass's sweep. Other projects, the load balancer pass, provider isolation, worker firewalls, start at boot and the sandbox fence run: they read Proxmox themselves and delete nothing on a VM's absence. The last step of an enabled project with a proved inventory is `ReconcileNetworkSpeeds` |
| `vmInventory.addresses`, `Service.ServerAddresses` | `internal/cloud/pve/vm_inventory_data.go`, `write.go` | A load balancer's appliance (tag `pc-lb-<id>`) is never asked for addresses: its row is its configuration, so a pair's VIP never enters a SERVER row. A stopped or paused VM has no agent and is known, not unknown |
| `InventoryUntrustedError` | `internal/cloud/inventory.go` | Typed failure; sync logs a repair-token warning. No root credential, automatic permission widening, timestamp heuristic or blanket empty-list exemption. Tokens unable to prove completeness retain rows and require operator repair. |
| `UpdateIfUnchanged`, `DeleteAndArchiveIfUnchanged`, `InsertIfAbsent` | `internal/cloud/inventory_repo.go` | Under a transaction row lock compare the complete proved row, then mutate; archive+delete commit together. Concurrent CIDR/owner/externalID changes invalidate proof even with an unchanged timestamp. New inserts never overwrite a concurrent row. |
| `inventoryFailures`, `ReconcileIsolationInventory` | `internal/cloud/syncjob/inventory.go`, `internal/cloud/pve/network.go` | Invocation-local failure suppresses later export callback, isolation/blank-VM passes and provider seed sweep. Scheduled isolation uses cached verified CIDRs, not a second filtered SDN census. A NAS processed earlier still reads unchanged preserved cache rows. |
| `ValidateTrueNASOwners` | `internal/platform/externalservice/truenas_ownership.go` | One provider per project for one canonical API backend + parent dataset. Reject duplicates regardless of credentials, `snatSources` or disabled state; those providers can still own existing exports. |
| `trueNASServices`, `checkShareOwner` | `internal/platform/project/cloud_shares.go` | Refuse automatic export changes, direct share mutations and export-bearing address release on a conflicting project before NAS writes. Sync also refuses duplicate SHARE caching. Other projects and other NAS backends/parents remain usable. |

A genuine empty inventory **does** archive when by-id missing responses and
complete effective visibility prove absence; the normal next share reconcile
removes those CIDRs. Underprivileged legacy tokens retain safely with a warning
rather than guessing whether an object moved into a hidden zone. This keeps delete-of-vanished and billing termination functional. Recovering
permissions preserves the original row IDs/ages and an unchanged second pass
settles at zero. This opt-in capability does not change other providers' existing
`KeepUnread`, node-offline status handling, vanish grace, moving rows, holder/build/
restore exclusions or CSI registry-owned VOLUME rows. Partial VM inventory, orphan-IP
release and independent seed cleanup need their own visibility proofs; this NETWORK
phase does not claim those paths are closed.

The NAS configuration comparison normalizes `https`/`wss`, host case, default port,
trailing API path and parent slashes. It cannot discover that two different hostnames
or proxy addresses lead to the same physical NAS: use one canonical endpoint per NAS
and disjoint parent datasets when separate providers are intentional. Do not resolve
DNS or compare API keys to guess backend ownership.

Regression evidence: fake PVE HTTP200-empty/partial + explicit403/masked404 + exact
ACL shadow + foreign-owner cases; actual PostgreSQL reconciliation and TrueNAS RPC
export updates across two failed rounds, restored visibility/settles0, and legitimate
delete/archive/export revocation. Generic reconciliation, grace and `KeepUnread`
regressions run alongside them. Operator repair: [PVE permissions](../../proxmox-permissions.md#inventory-visibility-repair).

## DNS creation authorization

```mermaid
sequenceDiagram
  participant U as Console / MCP / HTTP
  participant P as project handler
  participant DB as PostgreSQL
  participant R as Fixed trusted resolver
  participant D as PowerDNS authoritative API
  U->>P: challenge(project, provider, canonical zone)
  P->>DB: project try-lock, quota, scoped hash + PENDING(30min)
  P-->>U: TXT name + random256bit value ONCE
  Note over U,R: User publishes at existing DNS host, not a zone created first here
  U->>P: verify(challenge id, provider)
  P->>DB: project try-lock + atomic backoff/PENDING check
  P->>D: live available/foreign overlap check
  P->>R: exact-owner TXT over fixed TCP (total4s)
  P->>D: live available check again
  P->>DB: atomic re-read current auth/config/state → VERIFIED(10min)
  U->>P: create DNS_ZONE(name, ownershipId)
  P->>DB: global CREATE try-lock (all provider aliases)
  P->>D: live preflight
  P->>DB: final DB-only current authorization + row lock, commit CONSUMED
  P->>D: POST zone (no intervening preflight)
  D-->>P: created or uncertain failure
  P->>DB: cache created zone (proof stays CONSUMED even on failure)
  P-->>U: zone or safe actionable failure
```

- `powerdns.CanonicalZone` is the sole identity for new names: IDNA A-label, strict labels, recognized PSL suffix below
  its registry/private boundary. `_proxcloud-ownership.` is a constant record prefix, not a tenant query fragment.
- `LookupProofTXT` connects only to literal endpoints from operator policy, never tenant input or host system DNS. Exact
  question/ID/owner/TXT and no CNAME/DNAME/truncation; multiple RR chunks concatenate within one RR only. Conventional DNS
  trust, not DNSSEC. Any configured trusted endpoint can prove control; stale/missing answers only delay success.
- `dnsUpdate` uses `GetForUpdate` for **every** state mutation: stale verification/backoff/cancel cannot resurrect a
  consumed proof. No external DNS or PowerDNS work occurs inside a row transaction. No nested session lock is needed.
- `dnsProjectLock` uses try-lock429 to prevent one tenant's queued requests occupying the shared lock pool. Global
  create try-lock409 is held only for fresh, scoped, still-valid verified proofs and actual bounded upstream create.
  A10s total create deadline plus durable60s per-project attempt cooldown across every proof/provider bounds one valid
  owner's slow-backend retries. Busy/invalidated proofs spend no attempt; failed live preflight does.
- `CreateWithGate` calls `consumeDNSProof` **after** live preflight and **immediately before** upstream POST. Its short
  row transaction rereads current project/permission/provider/config and state, then commits single-use consumption.
  Revocation after that point is not rollback of an already authorized external request. A timeout requires checking the
  zone list; it never restores the proof. The post-create live overlap guard remains for operator/out-of-band races.
- Existing zones are not retroactively gated/deleted. Same-project parent TXT can prove a child; a foreign/operator
  overlap never can. Pending/verified records exclude no other project from challenge or proof.

## C4.1 Tenant network isolation

| Symbol | Location | Role |
|---|---|---|
| `pveCreateNetwork` | `internal/platform/project/cloud_network_pve.go` | `POST /project/{id}/cloud {type:NETWORK}` on a Proxmox provider |
| `HoldSDN`, `lockSDN`, `withSDNLock` | `cloud_network_pve.go` | Platform-wide `sdn-apply` lock (PostgreSQL), extended while the holder works; a crashed holder expires after 3 minutes. `HoldSDN` is the one way to take it: it polls without a database connection of its own, a request for 20 seconds and then 409, a project deletion for 4 minutes and then the next sweep. `withSDNLock` asks `BeforeApply` first: 409, nothing staged |
| `pvePickCIDR` | `cloud_network_pve.go` | Requested CIDR must sit inside `cidrPool`, be `/29` or larger and overlap nothing; blank picks the first free `/24` |
| `Service.SubnetCIDRs` | `internal/cloud/pve/network.go:298` | Every subnet on the cluster (all zones, all projects, foreign vnets), read under the lock |
| `Service.CreateNetwork` | `network.go` | Stages a VNet with its owner's alias (`VnetAlias`), then its subnet. The default `v<5 base36>` keeps the platform gateway, optional SNAT and, where supported, DHCP. With `gatewayMode: customer`, `xfw<5 base36>` gets one IPv4 subnet without a gateway, SNAT or DHCP in Proxmox. |
| `IsCustomerGatewayVNet`, `NetworkData` | `internal/cloud/pve/gateway.go`, `network.go` | The eight-character VNet name, not a cached field, identifies a customer gateway. Create and sync expose `network.gatewayMode: customer` only for these VNets. The provider switch controls creation, not use or deletion. |
| `Client.ListSDNSubnets`, `Service.CreateServer` | `sdn.go`, `write.go` | On a customer gateway network the first host stands in for the missing gateway on read. The static pool excludes it. Clients use it for their default route and DNS, even if their image specifies another resolver. |
| `pvePlanServer`, `GatewayPool`, `PublicIPRepo.Allocate` | `internal/platform/project/cloud_writes_pve.go`, `publicip_pve.go` | An ISO server requested as a gateway reserves the network's first host through a one-address pool. The allocation key prevents concurrent creates from reserving it twice. The gateway has no default route on its private card. |
| `TagGateway`, `Service.secureGateway` | `internal/cloud/pve/gateway.go` | The VM tag is the source of `server.gateway`. Before the private address filter opens, direct rules allow traffic to the VM from its subnet and restrict its private egress to that subnet. Security groups apply only on the public card, which keeps its one-address filter. |
| `VnetAlias`, `ValidNetworkName` | `network.go` | The owner marker on a vnet: `st:<projectId>:<name>`, or `st:<projectId>::<name in base64url>` for a name with a character Proxmox refuses, or accepts and then leaves out when it reads its file back (any letter outside ASCII). Both forms are read |
| `Service.LostNetworkOwners`, `Service.RestoreNetworkOwners` | `network.go` | Vnets of a project's NETWORK rows (id, zone, a subnet) that have no alias at all get the marker back. Called before the lists of each sync and by a project's teardown. A name too long for the alias is cut there, and `NetworkSyncProvider.MergeCached` keeps the whole one on the row |
| `splitRules` | `network.go` | An isolation rule whose source or dest is longer than the 512 characters Proxmox takes becomes one rule for each pair of parts, in its place |
| `sourceInPool` | `network.go` | Whether any network of a rule's source is in the pool. Such a project rule goes back above the DROPs when they are written again |
| `Service.ZoneDHCP`, `pveNetFlags` | `network.go`, `cloud_network_pve.go` | Whether Proxmox hands out addresses in a zone: the live zone's `dhcp` field, or for a zone not made yet what `EnsureZone` will give it (a simple zone, unless `ZoneConfig.NoDHCP`). The create defaults `enableDhcp` from it and refuses `true` with a `400` where it is false |
| `SubnetDetail`, `Service.NetworkDetail` | `network.go` | The one derivation of a NETWORK row's `cidr`, `gateway`, `snat`, `dhcp` and `subnetDetails`, used by the sync and after a subnet action: `dhcp` is true only when the first subnet has a DHCP range and the live zone runs a DHCP server |
| `Service.VnetStaticPoolFor`, `staticHostRange`, `dhcpRange` | `internal/cloud/pve/network.go` | Platform-assigned IPv4 hosts are independent of PVE DHCP sizing. `/29` and `/30` static pools use usable hosts; `/28` and larger retain network+10. Network/broadcast and gateway endpoints are excluded; `pickPublicIP` skips a gateway inside the span and allocated addresses. Malformed, IPv6 and `/31`–`/32` static subnets fail without returning empty range endpoints. DHCP keeps its `/28` minimum. |
| `ZoneIDFor` | `network.go:341` | Per-project EVPN zone id: `p` + 7 base36 chars of `sha256(projectId)` (8 chars, the PVE limit) |
| `Service.EnsureProjectZone` | `network.go:353` | Stages the project zone from the default EVPN zone template; next free VRF VNI (from 10000); a zone whose delete is staged comes back with its running values; refuses an id collision with another owner |
| `isolationRules`, `projectIsolationRules`, `Service.isolationOwner` | `network.go` | This portal's provider-wide DROPs, one project's ACCEPTs, and the comment that marks the DROPs as this portal's (below) |
| `Service.ReconcileIsolation` | `network.go` | Brings the cluster firewall to the rule set: rebuilds this portal's DROPs when they are missing or the networks changed, then this project's ACCEPTs over all its subnets. Called on every network change and, per project, from the sync job |
| `Service.deleteClusterRule` | `network.go` | Deletes a rule by identity: fresh position, sent with the list's digest, so a list edited in between can never cost another rule |
| `Job.reconcileIsolation` | `internal/cloud/syncjob/job.go` | Per sync cycle and project, under the `sdn-apply` lock; a scheduled run waits for it for 4 minutes in all, then a busy lock skips to the next cycle |
| `Client.ManagementCIDRs` | `internal/cloud/pve/cluster.go` | The networks of the bridges carrying a node's own IP or gateway; always blocked |
| `Service.ApplyAndWait` | `network.go` | `BeforeApply`, then `Applying` (writes `config.networkApplied`), `PUT /cluster/sdn` and wait for the task, 10 minutes at most |
| `Service.BeforeApply`, `Service.LegStates`, `ApplyRefused` | `internal/cloud/pve/applyguard.go` | Refuses an apply while a node has a hand-made leg on the platform bridge of any provider's installation where a node may need one (`LegBridges`, the condition of the node leg command) or could not say so, has an unapplied network edit or cannot be read, and while an SDN edit that is not ProxCloud's is staged (a vnet's alias alone is no such edit: it is a label); `config.network.applyGuard: "off"` switches it off |
| `Job.checkNetworkChanges` | `internal/cloud/syncjob/job.go` | Per sync cycle and provider: stores the guard's answer as `config.networkChanges`, one alert and audit row per change |
| `Job.checkTenantPath`, `lostPaths` | `internal/cloud/syncjob/tenantpath.go` | Every minute for 12 minutes after an apply, and while the path is lost: the Proxmox nodes on which no worker of a tenant cluster reports to its API server any more, as `config.tenantPath`, one alert and audit row when a node is lost, one audit row when none is left |
| `pveDeleteNetwork` | `cloud_network_pve.go` | Refuses while a pool VM NIC uses the vnet; deletes, re-reconciles, stages an empty project zone for removal, applies once (PVE accepts both in one apply) |
| `Client.AddClusterFirewallRule`, `DeleteClusterFirewallRule` | `internal/cloud/pve/firewall.go` | Cluster firewall REST calls |
| `Repo.Grants`, `Service.peerRules`, `Client.PeerMismatch` | `internal/cloud/peering/peering.go`, `internal/cloud/pve/peer_rules.go` | Active grants matching both network rows, checked against live owners, default zone, exact ranges, for a simple zone a cluster of one node without a dedicated VRF and, for tunnels, the selected gateway. A failed grant read aborts reconciliation rather than treating it as an empty set. |
| `Service.MarkEnded`, `Joined`, `ClearEnded` | `peer_rules.go` | Write a disabled range marker, check whether an enabled cluster ACCEPT still joins the ranges, then remove the marker after cleanup grace. |
| `SettlePeering`, `SweepPeerings`, `endProjectPeerings` | `internal/platform/project/network_peering_work.go` | Apply, read back and withdraw under the SDN lock, and between locations check the tunnel before a peering counts as connected; the minute job retries failures and checks health: it looks at a connected peering without the lock, over SDN lists read once per location (`Client.PeerSnapshot`), and takes the lock to read it again only when something must change. It yields the lock between the connections that need it and defers unreachable locations for the rest of the pass. Teardown confirms withdrawal locally before releasing ranges. |

**Isolation modes** (`config.network.isolation` on the provider):

- `shared` (default): every tenant vnet sits in the provider's default zone, one
  routing domain. The rule set below drops traffic between tenants.
- `evpn-per-project`: each project gets its own EVPN zone (its own VRF) with id
  `ZoneIDFor(projectId)`. The same rule set still applies, because exit nodes leak
  every VRF into the default table and the VRF alone is not a wall.

**Managed rule set in the cluster firewall**, top to bottom (first match wins). Here `blockedCidrs` includes
`network.peerBlockedCidrs` at read time (`ExternalService.PVENetworkConfig`). Only an explicit
`PUT /service/{id}/peer-fence` writes the peer list. The handler checks the proposed CIDRs under
`PVEProvidersLock` (`admin/peer_fence.go`). Sync uses the saved list without regenerating it.
See [Several Proxmox clusters](../../cloud-integration.md#several-proxmox-clusters).

1. Four baseline rules per project, comment `proxcloud:isolation:<projectId>`, which are all `source=<project subnets>
   dest=<project subnets>` (absent when the project has no subnets, since an empty field means
   "any"): `FORWARD ACCEPT` on every port, and `IN ACCEPT` for UDP 53 and 67, for TCP 53 and for
   ICMP. The `IN` rules decide what reaches the project's own gateway addresses, which are addresses of the
   node wherever Proxmox holds the gateway: DNS, DHCP renewal and ping, and no other port. They do not decide
   traffic between machines. Proxmox puts the datacenter's `IN` rules into the node's input chain (table
   `inet proxmox-firewall`, chain `cluster-in`), and a machine's own rules into the table
   `bridge proxmox-firewall-guests`, which does not read them. A machine without an address asks for one
   from `0.0.0.0`: no rule of this set matches that, so the node's own rules and input policy decide it.
   A project with a subnet outside `cidrPool` (a network made under a former pool, which rule 3 does not name)
   has two more, `IN DROP` for every other TCP and UDP port (`retainedGatewayDrops`).
2. `FORWARD DROP source=<cidrPool> dest=<cidrPool>`.
3. `IN DROP source=<cidrPool> dest=<cidrPool>`: a gateway address lives on the node, so
   pinging another tenant's gateway is input, not forward. It also drops what the project's own
   `IN ACCEPT`s leave out: every other port of the node on the project's own gateways.
4. `FORWARD DROP source=<cidrPool> dest=<management networks, blockedCidrs, sandboxCidrs>`.
5. `IN DROP source=<cidrPool> dest=<management networks, blockedCidrs, sandboxCidrs>`: an exit
   node's own addresses are reached through input, not forward.
6. Only with `network.sandboxCidrs` (the sandbox cluster's worker vnet): `FORWARD DROP` and `IN
   DROP`, `source=<sandboxCidrs> dest=<cidrPool, management networks, blockedCidrs>`. Sandbox
   workers leave through an exit node that SNATs them to a node address, which the NAS exports and
   the management hosts admit, so their drop must happen here, before the rewrite. An entry that
   overlaps `cidrPool` or a blocked network (the management networks included) is refused (the
   reconcile fails and writes nothing). Above these two, `FORWARD ACCEPT` and `IN ACCEPT` over TCP from
   `<sandboxCidrs>` to each `address:port` the workers' VM firewall opens out (`config.sandbox.registry`,
   `buildStorage`, `portal`; `ExternalService.PVESandboxEndpoints`), one address and port per rule: such an endpoint
   may sit on a management network (the lab's build bucket does), and the DROP would otherwise undo the VM
   firewall's opening. An endpoint inside `cidrPool` or an operator `blockedCidrs` range is never opened. The isolation
   gate reads these as part of the exact rule set. Below the endpoints and still above the two DROPs, only for a
   provider whose `config.sandbox` names `controlPlane` and `peers` (a sandbox group of a managed platform's cluster,
   whose API address and node range are blocked networks): one `FORWARD ACCEPT` from `<sandboxCidrs>` per flow of
   `pve.clusterFlows` (TCP 6443 to the API address; TCP 6443, UDP 8472, TCP 4240 and ICMP to the peers), the same
   list the workers' VM firewall is rendered from (`pve.SandboxClusterAllow`, through
   `ExternalService.PVESandboxEndpoints`). `FORWARD` only: the destinations are guests, and no port of a node opens.
   A flow into `cidrPool` is never opened.

**Peering additions to the rule set.** A site that has not used peering or site tunnels has none of these rules.
The table shows how the added rules interact; the baseline isolation rules above still apply.

| Rule | Marker or owner | Scope and precedence |
|---|---|---|
| Enabled `FORWARD ACCEPT` | `proxcloud:isolation:<projectId>` | Source and destination both match the union of the two agreed sets of CIDRs (split if necessary). Above the managed isolation and tunnel DROPs that would shadow it. One grant on the requester project at one location, or a grant on each side at different locations. Each peering keeps its own rule set; A–B plus B–C does not admit A–C. |
| Enabled `IN ACCEPT` (UDP) | `proxcloud:tunnel:<remoteServiceId>` | Source is the remote gateway's IPv4 address; destination port is the local WireGuard port. No tenant node services are opened. |
| Enabled `FORWARD DROP` (two rules) and `IN DROP` | `proxcloud:tunnel:<remoteServiceId>` | Drop forwarded traffic from and to the remote pool and node input from that pool. Present before a gateway command is shown and retained while a saved or running peer still carries the pool. |
| Disabled `FORWARD DROP` | `proxcloud:peering-ended:<id>` | Source is the requester's agreed ranges and destination is the receiver's; the marker matches no packets. Written before withdrawing the ACCEPT. The node script checks flows in both directions and skips flows still covered by an enabled range ACCEPT. |

Node-level rules run before the cluster's forwarding rules. Established flows can also bypass the
cluster rules, so rule readback confirms new-flow withdrawal, not established-flow cleanup. For a tunnel,
`proxcloud_peering` is a separate nftables table on the gateway with a forward hook at priority `-10`.
It drops traffic to or from a remote pool on the wrong interface. The portal cannot read the live table.
See [Connections between networks](../../cloud-integration.md#connections-between-networks).

### Connect and end a peering

The `networkPeering` row is written before any tenant ACCEPT. A waiting request records both IDs and
only the requester's ranges. Acceptance validates the reviewed IDs and ranges against live Proxmox and
resource rows under the SDN lock; the activation transaction rechecks the project and provider bindings
under `PVEProvidersLock`. Same-project requests and eligible browser sessions managing both projects
can activate a new request without a second call.

```mermaid
sequenceDiagram
  autonumber
  participant A as Requester
  participant B as Receiver
  participant H as Project handlers and sweeper
  participant R as peering.Repo
  participant F as Cluster firewall at each location
  participant N as Node clean-up timer

  A->>H: Request connection by network and project IDs
  alt Separate consent required
    H->>H: Check requester path only
    H->>R: Store PENDING and the requester ranges
    B->>H: Read request and accept the reviewed IDs and CIDRs
    H->>H: Check both live networks, isolation and tunnel if needed
  else New request eligible for immediate activation
    H->>H: Check both live networks, isolation and tunnel if needed
    H->>R: Store PENDING in the activation transaction
  end
  H->>R: Activate with validated ranges and bindings
  H->>F: Reconcile exact range ACCEPTs and read rules back
  H->>R: Record applied after every location confirms
  A->>H: End connection, either side can do this
  H->>R: Mark REMOVING
  H->>F: Write disabled end marker, remove ACCEPTs
  N->>N: Read the local copy of cluster.fw
  N->>N: Clear matching established flows not still allowed
  H->>F: Confirm no joining ACCEPT and check enforcement
  H->>R: Record withdrawal, release the subnet edit and deletion guard
  Note over H,N: Timer cleanup is independent of API readback
  H->>F: Clear marker no earlier than three minutes after withdrawal
  H->>R: Delete the ended row
```

When an apply or withdrawal cannot be confirmed, the minute job retries. A connection at two locations
can stop admitting new flows as soon as either site withdraws its rule, but ordinary subnet mutation
and network deletion remain held until withdrawal is confirmed at both. Project teardown instead confirms
local withdrawal before freeing local ranges; see [sequence (c)](#sequence-c-project-teardown).

**Layer 1, the sandbox workers' VM firewall** (`internal/cloud/pve/sandboxfw.go`, `syncjob/sandboxfw.go`, provider
`config.sandbox`). The rules above see routed traffic, and on a node with `net.bridge.bridge-nf-call-iptables` at 1
(the legacy firewall sets it; a node moved to nftables keeps it until its next boot) also the frames bridged between
two guests of one bridge. Every VM of the sandbox pool also gets `firewall=1` on each
NIC, VM options `policy_in`/`policy_out` `DROP` with `ipfilter` and `macfilter`, and as its only rule a reference to a
cluster security group `sbx<pool hash><content hash>` whose rules all ACCEPT: its control plane's API and konnectivity
ports, DNS to the configured resolvers, VXLAN, Cilium health, MetalLB memberlist and the kubelet between workers (IP set
`<group>-n`), the kubelet from `kubeletSources`, with `config.sandbox.proxy` TCP 443 from the entry appliance's vnet
address to `sandbox-proxy`'s MetalLB address alone (SB4), with `config.sandbox.registry` TCP out to the sandbox
registry's address and port alone (SB6a), with `config.sandbox.buildStorage` TCP out to the template build bucket's
address and port alone (SB6b), with `config.sandbox.portal` TCP out to the portal API for wakes (SB7), and the
internet (IP set `<group>-o`: everything minus the private
ranges, the management networks, every node address, the sandbox's SNAT address, `blockedCidrs`, `cidrPool`, the
sandbox subnet and the control plane) over TCP on every port but 25 (`1:24,26:65535`: no direct SMTP from a worker),
UDP and ICMP, as three rules and no other IP protocol. With every
rule an ACCEPT under DROP policies, no order or partial write opens anything; a changed set is a new generation that
workers move to before the old one is deleted. `ipfilter-net0` is the worker range until its Node joins, then pinned
to the Node's address once (read only while the worker is tainted, never followed after) plus the MetalLB range. The
sync job applies it every cycle and only then takes the `proxcloud.io/unsecured` taint off a worker at least 20 minutes
old; a cleared worker found unfenced (the datacenter firewall off included) gets the taint back. Details:
[managed-sandbox.md §2](../../managed-sandbox.md#2-layer-1-the-vm-firewall-on-the-workers-sb2b).

**Layer 1b, the host anti-spoof guard** (installer `sandbox-icmp-guard.py` + a systemd timer on every `pve` node).
PVE's bridge firewall accepts ICMP error types and conntrack established/related before the per-NIC `ipfilter`, so a
worker can forge their source. The guard installs a host nftables chain (`table bridge proxcloud-sandbox`, prerouting
priority -300, before PVE's) that drops any IPv4 frame leaving a worker's tap whose source is not in that worker's
`ipfilter` set, read from PVE's cluster config each run; every node pins every worker, so a migrated one is covered. It is the installer's and not the sync's: the portal's PVE token reaches the API, never a node shell.

<a id="networks-behind-a-customers-gateway"></a>**Networks behind a customer's gateway** (VNets `xfw*`, `internal/cloud/pve/gateway.go`). The node has no address on such
a VNet and routes nothing for it. This is the path of a client without a public NIC; a client with one has its default route
there and does not pass the gateway:

```mermaid
flowchart LR
  client["client server<br/>default route and DNS: first host"] -->|"VNet xfw*, layer 2 only"| lan["gateway server, net0<br/>first host, open address filter"]
  lan -->|"routing and NAT in the guest"| wan["gateway server, net1<br/>security groups, one address"]
  wan --> public["public network"]
  node["Proxmox node"] -. "dropped both ways by the node rules" .- client
```

A router sends packets with addresses that are not its own, so the filter on `net0` has to be open. All bridges of a node
share one connection table, and Proxmox accepts a known connection before its other rules. A packet with a forged source
could therefore make a connection to another project's server look known. Three protections stand against this:

1. **The node drops all traffic between itself and bridges `xfw*`**, in both directions (nftables table
   `bridge proxcloud_xfw`). This is the boundary between projects for these networks. The operator installs it on every
   node. ProxCloud neither installs nor reads it.
2. **Connections of these bridges are in a connection zone of their own**, set by the same table before Proxmox's rules
   see the packet. What is known there is not known on any other bridge.
3. **The VM's own rules** (`ensureGatewayRules`, comment `proxcloud:gateway`) come before the open filter at the create:
   `net0` takes traffic from its subnet and sends to its subnet, and drops everything else it sends. Group rules name
   `net1`, so no security group can widen `net0`. The filter of `net1` holds one address.

The first two hold also while the third is changed by hand in Proxmox. The project ACCEPTs and the DROPs above stay as they
are for these subnets. A gateway can fill the connection table of its node as any server can
([security model](../../security-model.md#quotas-and-noisy-neighbors)).

**Who owns the DROPs.** A cluster normally has one portal, which owns its DROPs outright: a
changed `cidrPool` or `blockedCidrs` replaces them and leaves none behind. Their comment is
`proxcloud:isolation` for the default pool prefix `pc-` (clusters already running need no
migration) and `proxcloud:isolation/<poolPrefix>` for any other. A portal only rewrites DROPs
carrying its own comment, and only moves ACCEPTs inside its own pool, because those are the only
ones its new DROPs can shadow. So a second portal on the cluster, with another pool prefix, can
never remove the DROPs protecting the first one's tenants, whatever its pool. What this does not
give two portals with different pools is isolation between them: add each portal's pool to the
other's `blockedCidrs`.

These are cluster rules, not vnet rules, because traffic between subnets is routed by
the node: on PVE 9.2 with `proxmox-firewall`, vnet `FORWARD` rules only see frames
switched inside one vnet bridge, and a routed packet never hits them. Traffic inside
one vnet is switched and needs no rule. There is deliberately no blanket
`DROP source=<cidrPool>`: it would also drop egress to the internet through SNAT.

What gives a subnet its way out is Proxmox's SNAT rule on the node, and Proxmox leaves that rule behind when SNAT is switched
off or the subnet is deleted. A script on each node removes it
([leftover SNAT rules](../../cloud-integration.md#leftover-snat-rules)); the portal cannot see whether it is installed.

Addresses: PVE offers DHCP on simple zones only (`dhcp` on an EVPN zone is refused). On a
zone without DHCP (EVPN, VLAN, a simple zone without `dhcp`) the platform allocates the server's `net0` address when it clones the VM
(`VnetStaticPoolFor`, `staticHostRange`, `PublicIPRepo.Allocate`, a row on NIC `net0`), writes it to `ipconfig0`,
and pins `ipfilter-net0` to that `/32`. A valid `192.0.2.0/29` with gateway `.1` allocates `.2`–`.6`;
large subnets retain the network+10 reservation (an upper `/25` starts at `.138`, not `.10`).
The range uses whole IPv4 addresses and never crosses its subnet or includes network/broadcast.
An interior gateway remains inside the span but is never allocated. The network-create API still
accepts `/29` or larger; accepting backend `/30` static hosts does not widen that API. DHCP ranges
are separate and retain their minimum 16-address subnet. On a DHCP zone the set is the subnet plus `0.0.0.0`,
because `proxmox-firewall` checks ipfilter before `dhcp=1` and would drop DISCOVER. A load balancer's appliance
gets neither: `SecureVM` reads its tag and writes `dhcp=0` and no `0.0.0.0`.

```mermaid
flowchart LR
  classDef impl fill:#e6f4ea,stroke:#1e7e34,color:#0b3d1a

  subgraph pa["Project A"]
    va1["vnet A1<br/>subnet in cidrPool"]:::impl
    va2["vnet A2<br/>subnet in cidrPool"]:::impl
  end
  subgraph pb["Project B"]
    vb1["vnet B1<br/>subnet in cidrPool"]:::impl
  end
  inet["Internet via SNAT"]:::impl

  mgmt["Node management networks,<br/>blockedCidrs"]:::impl
  sbx["Sandbox workers<br/>sandboxCidrs"]:::impl

  va1 <-->|"ACCEPT: own subnets"| va2
  va1 -.-x|"DROP: dest in cidrPool"| vb1
  va1 -.-x|"DROP"| mgmt
  va1 -.-x|"DROP"| sbx
  sbx -.-x|"DROP: to cidrPool, mgmt"| mgmt
  sbx -.-x|"layer 1, VM firewall: DROP but own CP, DNS, workers, internet"| mgmt
  va1 -->|"egress allowed"| inet
  vb1 -->|"egress allowed"| inet
```

Invariants:

- The CIDR pick and the vnet staging happen under the same lock, so two concurrent
  creates cannot land on one range, and `SubnetCIDRs` also sees staged networks.
- The rule set is reconciled **before** the SDN apply. If reconcile or apply fails, the
  vnet is unstaged and the apply re-run. New DROPs go in before old rules go, so every
  step fails closed.
- An `ACCEPT` to replace that names a subnet the project no longer has goes before the new rules are
  added. One that names only subnets the project has goes after them, so a changed rule set or an added
  subnet leaves no moment without the `ACCEPT`. This is about the project's rules alone, with the provider-wide
  DROPs current. When those change (blocked networks, sandbox range, pool), `rebuildIsolation` puts the new
  DROPs above the ACCEPTs and adds the ACCEPTs on top again last: for these writes traffic inside a project,
  its DNS and DHCP renewal included, is dropped.
- A new rule goes to the top of the list, above rules made by hand, whose order among themselves stays. A
  restriction of a project's DNS, DHCP or ping by hand belongs in the firewall of the nodes, which comes first.
- Every sync cycle reconciles each project, so a project made before a rule change gets it
  within 15 minutes and a rule deleted or disabled by hand comes back (the compare includes
  `enable`; so does the lookup of a rule to delete, so a disabled copy goes and its enabled twin stays). An
  up-to-date cluster takes no write.
- A node that is down does not block a network change: its networks are left out of the check,
  DROPs already in place stay until it is back, and the project's ACCEPTs are still set.
- Rules are deleted by identity with the list's digest. PVE has no rule ids and refuses a
  stale digest, so an operator or a second portal editing the list cannot make a delete hit
  the wrong rule.
- The test connection (`internal/platform/admin/pveadmin.go:47`) refuses a cluster
  whose datacenter firewall is off or where a node still runs the legacy iptables
  firewall (it ignores FORWARD rules), so the rules above are actually enforced. It warns about
  each network store (NFS, CIFS, GlusterFS, iSCSI, external Ceph monitors) whose server is outside
  the dropped networks: a vnet's NAT gives its
  traffic a node's address, which a NAS export to the nodes admits.
- Verified live on PVE 9.2 in both isolation modes, on one node and across nodes: same
  project reaches its other vnets, another tenant and the management network are dropped,
  SNAT egress works, a spoofed source address is dropped. Verified again with packets for the
  gateway rules, the sync reconcile (rules removed by hand, traffic state before and after) and
  two portals with different pools on one cluster.
- Outside this rule set: a public NIC is bridged straight to the uplink, so no cluster rule
  applies and the VM reaches whatever the uplink routes. Filtering that is the operator's edge
  (see Public networks in the operator docs).

## One-click apps

| Symbol | Location | Role |
|---|---|---|
| `AppRunner`, `runApp`, `appWork.save` | `internal/platform/project/cloud_app_run.go` | Claim one leased step, lock the app before reading it, pause the deadline during suspension through VM resume and for up to two hours of server locks per run, and checkpoint the row and instance together. Complete and audit the run in one transaction. |
| `appWork.server`, `rules`, `boot`, `address`, `name`, `certificate` | `internal/platform/project/cloud_app_run_steps.go` | Record the create's VM identity and private allocation, then configure the firewall, start the guest, attach its public NIC, set the cloud name and wait for certificate material as needed. |
| `appWork.apply`, `health`, `rules`, `dns` | `internal/platform/project/cloud_app_run_steps.go` | Push and record one attempt before starting it; seal the result and remove one-time inputs before guest cleanup. Check each role before opening inbound ports, then reconcile customer DNS and publish links. |

## C4.2a Load balancers

| Symbol | Location | Role |
|---|---|---|
| `Handler.pveCreateLoadBalancer`, `lbPlugPublic` | `internal/platform/project/cloud_lb_pve.go` | Row first, then a server build with no group and no seed; public NIC before first boot, and the address's `FLOATING_IP` row with its allocation (`lbOwnAddressRows`; a failed build releases the address (`releaseBuild`) and `lbDropAddressRows` archives the row of each address that is no longer allocated; every pass writes a row that is missing) |
| `Handler.pveBuildServer` | `internal/platform/project/cloud_writes_pve.go` | The server create shared with `pveCreateServer`; `pveAppliance` is what only the platform can set |
| `Handler.pveLBApply`, `lbApplyLocked`, `lbApplyPair`, `validHTTPPolicy`, `httpConfigFits`, `lbPushErr` | `cloud_lb_pve.go`, `cloud_lb_pair_pve.go`, `cloud_lb_http_apply.go` | `lbEnabledProject` and `lbStillEnabled` guard starts and pushes. Suspension waits for the lock (`WaitForLoadBalancers`). For tenant HTTP rules or cookie sessions, check the stored policy before starting a VM and the resolved HAProxy file and encoded write size before comparing hashes or changing firewalls. Push changes to the standby first. Classify failures without recording guest diagnostics or provider responses. `mayServeHTTPPolicy` applies the same rollout order and error handling to the removal of the last rule or cookie, until a configuration without them has converged (`httpPolicyServed` on the row). On every tenant balancer, keep TLS ports without a usable certificate closed. |
| `Handler.ReconcileLoadBalancers` | `cloud_lb_pve.go`, via `syncjob.WithLoadBalancers` | The pass on every sync; a stopped appliance is started here |
| `lbConfigurationCurrent` | `internal/platform/project/cloud_lb_converged.go` | A configuration save clears `converged`. Only a complete tenant balancer apply can set it, after the serving check or push; for HA both appliances must have the desired files and roles. A single appliance rechecks firewall rules even on an unchanged HAProxy hash after an edit. |
| `Handler.lbMemberAddress` | `cloud_lb_pve.go` | The ownership check of a member: pool, stamp, allocation on the balancer's network and subnet |
| `Handler.pveApplianceGuard`, `lbOwnerOf` | `cloud_lb_pve.go` | 409 on a tenant's direct action on the VM, its disk or its address; the VM's own tag decides, the balancer's record when it has no row yet |
| `refuseAppliance` | `lb.go`, in `AddVolume`, `AttachVolume`, `AttachTargets`, `CreateImage` | A request cannot name the appliance as a target |
| `Service.undoBuild`, `VMLeftError` | `internal/cloud/pve/write.go` | A failed create destroys its VM, only while it has the build's uuid (its build name before the uuid is known) and the job its lease; its addresses go back only when PVE confirms it is gone. Every server create |
| `CheckLBCertificate`, `lbBindTLS`, `haproxyTLS`, `Service.pushCertificates`, `lbCertPrune`, `lbCertStateFn`, `lbCertFaults` | `internal/cloud/pve/lbtls.go` | TLS on an appliance: the checks of an upload (key belongs to the first certificate, chain order, no SHA-1, MD5, MD2 or RIPEMD-160 signature but a certificate's own, RSA 2048 to 8192 or ECDSA P-256 / P-384, no passphrase, 5 certificates, 16 KiB) and the file it makes; the `ssl crt ... [alpn]` of a bind line and the three policy lines of `global`; the delivery before the config (directory made 0700 and proven, the files the appliance does not hold already written inside it, 0600 proven, moved in place) and the removal of files no served config names; what the certificate directory and its files are on an appliance (`certstate`: modes, owners and each file's SHA-256) and which of a config's files are missing, other bytes or not root's alone |
| `Handler.lbCertCreate`, `lbCertList`, `lbCertGet`, `lbCertReplace`, `lbCertDelete`, `lbCertStore`, `lbCertNewContent`, `lbCertDeliver`, `lbCertPlaces`, `lbCertsLocked`, `lbWaitingRefusal`, `lbCertOpen`, `lbResolveCerts`, `lbApplyCerts` | `internal/platform/project/cloud_lb_certs.go` | A project's certificates (`lb_certificates`): the five routes, new content under the same id and its push to every balancer that names it until each appliance was seen with it (`lbCertDeliverTo`), where it was seen in service (per appliance and generation), a certificate still being issued left out of the config, one lock over a save that names a certificate and its delete, the blob sealed with `textcrypt.BlobKeys` and bound to project and id, the 409 while a listener names one, the listener's certificate ids resolved to file names at `UPDATE_CONFIG` and opened at an apply; a certificate that cannot be resolved stops the push and is named in the row |
| `Handler.DeliverCertificates`, `certDeliverBalancers`, `certDeliverBalancer`, `certBehind`, `certsNow`, `certSweep`, `certPlacePass`, `SetCertificateWriter`, `CertificateCheck`, `CertificateEnsure`, `CertificateMaterial`, `CertificateRelease`, `teardownCertPlaces` | `internal/platform/project/cloud_cert_places.go` | Where certificates are used. The loop that asks every place again until it was seen with the content of now: load balancers by the generation each appliance was seen with, every other place by its row of `certificatePlace` and the writer of its kind. A balancer is looked at again under its lock (`lbApplyWhen`), and one whose stopped VM the apply started until the pair is whole, six times at most (`lbApplyAgain`). One lock per place for deliveries and removals, `revision` so that a writer of before a change of certificate records nothing, `deletingAt` before anything is taken away, the calls other parts of the portal make, and the places of a project that is being deleted |
| `Handler.RenewCertificates`, `certRenew`, `certOrder`, `certDue`, `certRenewAt`, `certAskWindow`, `PublishCertificate`, `CertificateDoor`, `certWatchPass`, `certContent`, `certManage`, `certCreate`, `certRenewNow` | `internal/platform/project/cloud_cert_issue.go` | Certificates the portal gets. The loop that orders what is asked for or due, the moment of a renewal, the new content stored only while the row still asks for exactly that, and the hold: `certContent` is the only way to a certificate's content for a place, and gives out none the portal got while the database looks restored, nor one that has ended |
| `Handler.certAlarmPass`, `certAlarmsOf`, `certAlarmKeep`, `certAlarmSend`, `SetCertificateMail` | `internal/platform/project/cloud_cert_alarms.go` | What is wrong with a certificate for long enough that somebody has to look, one row each, and one mail to each owner of the project, with what became of it |
| `acme.Engine.RenewalWindow`, `Hurry`, `Close`, `Open`; `Locked`, `Cancel`, `CancelUnless` (`engine.go`) | `internal/acme/renew.go` | When the authority wants a certificate renewed, an order that waits set going now, and the end of all orders of a project; an order ended together with the change that makes it useless |
| `Handler.certRevoke`, `certRevokePass`, `certMayServe`, `certWaitsFor`, `certRevoked`, `certDropAccounts`, `certRevocationOf` | `internal/platform/project/cloud_cert_revoke.go` | The request that marks a certificate and opens the receipts, what a revocation waits for (the new certificate, its places, and every other load balancer that was not seen with its configuration of now), the loop's part, the note on the certificate that its content is revoked, the accounts of deleted projects once no receipt is open, and what the page says |
| `acme.Revocation`, `Engine.AskRevocation`, `Revocations`, `Revoke` | `internal/acme/revoke.go` | The receipt of a revocation on the row of the order that made the certificate, and one try to have the authority do it: "already revoked" is a yes, a failure is tried again later, and the end of the certificate ends the receipt |
| `certWatch.since`, `certMark`, `certLocked` | `internal/platform/project/cloud_cert_issue.go` | What a place was seen with counts only since the portal was last away; the order of the two locks for whoever deletes a certificate or changes what it asks for |
| `certLook`, `certDoor`, `certRefused`, `CertificateDNS`, `certProveWriting`, `certTokenInUse`, `dnsNameHolder`, `CertificateSite` | `internal/platform/project/cloud_cert_door.go` | How each name of a certificate is proved for the project, or what somebody has to do; the names below the site's own ending that are refused at once; the writer of the proofs, which takes a door of the names engine before a token, and before an order has the token of a door prove again that it may write; whose server an automatic name is for |
| `Engine.Doors`, `Prove`, `Unprove`, `Proving`, `label` | `internal/cloud/dnsnames/door.go` | Which way is open to a challenge name for a project, and one value written and taken out through it. For the site's zone the site writes; a value is found again by the rows, whichever way is open by then. A zone that its domain does not ask is no way |
| `Credentials.For`, `AddTXT`, `RemoveTXT` | `internal/cloud/dnsnames/proof.go` | The TXT value of a proof with a DNS token of the project: the token with the longest domain (one that was refused is passed over), a refusal marked, a value removed with whichever token still reaches it |
| `reversedns.Service`: `Set`, `Clear`, `ClearName`, `Keep`, `EndProject`, `change`, `changeHeld` | `internal/cloud/reversedns/service.go` | Every change of a wanted reverse name, under the lock of its address. `changeHeld` refuses who holds the address no more (`Held`, `PublicIPRepo.HoldsAddress`). What stood there for the holder before goes to `remove` |
| `reversedns.Service`: `Pass`, `settle`, `work`, `write`, `save`, `finish` | `internal/cloud/reversedns/pass.go` | The pass over all rows and the one step for a row. `write` locks the address and stores what it is about to do right before the write; `save` gives way to a newer wish or to another pass; `finish` removes the row and lifts the hold of the address in one transaction |
| `reversedns.Service.Release`, `PublicIPRepo.free`, `Hold`, `Holding`, `Lift`, `HasHolds` | `internal/cloud/reversedns/service.go`, `internal/platform/project/publicip_pve.go`, `cloud_reverse_dns.go` | The hold of a released address. A release locks the allocation, then the row of the name, and makes a hold of the allocation when a name may stand in a zone of the portal. `write` notes what it sends in one transaction with its look at the allocation, so a release finds it; `finish` calls `Lift`. `free` deletes only the public rows it locked and asked about. With the hold the row of the name gets another revision, so a pass that read it before can neither save nor finish. An address of the internet that is allocated or held on one network of the provider is taken on all of them (`takenOnInternet`, `errTakenElsewhere`). `HasHolds` keeps the provider from being deleted. `work` asks `Holding` when the zone is gone, so that the wait for the TTL goes on |
| `Handler.publicAddresses`, `reverseNameSet`, `reverseNameRemove`, `reverseOffered`, `reverseNameOf` | `internal/platform/project/cloud_reverse_dns.go` | The customer's routes: which addresses take a name, and what the holder of an address sees of its row |
| `reversedns.Zones`: `Check`, `Create`, `Zone`, `Set`, `Here`, `CheckNow`, `Pass`, `Delete` | `internal/cloud/reversedns/` (`zones.go`, `zone_dns.go`, `zone_pass.go`) | Inventory and verify IPv4 PTR sets, prepare `proxcloud:site` zones, and check parent NS, DS and RFC 2317 aliases before accepting delegation. PTR replacements use `Engine.Edit` and compare against known values. A customer write rechecks its address revision under the zone lock. |
| `Handler.routeReverseZones`, `reverseProviderFree`, `checkReverseRepoint`; `Handler.ReverseZonePlace` | `internal/platform/admin/reversezones.go`, `internal/platform/project/cloud_dns_names.go` | Operator routes, provider-reference guard, authoritative zone comparison before repointing the API, and reverse DNS places without certificate endings. |
| `LBSpec.Validate`, `lbPoolProtocolOf`, `lbFamily`, `lbFrontendMode` | `internal/cloud/pve/lb.go` | The listener's protocol (`tcp`, `udp`, `tls`, `http`, `https`) and the pool protocol it needs; `tls` and `https` served by HAProxy with certificates (`lbtls.go`), `udp` served on a pair (`LBSpec.HasUDP`, `lblvs.go`) with its own checks (`udp-connect` with `payload` and `requireReply`, `tcp`, `http`, `none`); one listener per (transport, port); no HAProxy frontend for a protocol HAProxy does not serve; the ranges of the layer 4 options (connection limit, timeouts, persistence, PROXY version, health check type and figures) |
| `lbSpecOfRequest` | `internal/platform/project/cloud_lb_pve.go` | The body of `UPDATE_CONFIG` into an `LBSpec`: a `400` with the reason for what the balancer cannot do; a body from before the listener protocol reads as it did. `lbHTTPShape` (`cloud_lb_http.go`) first checks the exact keys of each HTTP rule and cookie, which the typed decoder would drop or read in another case |
| `Handler.pveLBUpdateConfig` | `internal/platform/project/cloud_lb_pve.go` | With `expected`, compare listeners and pools against the row reread under the balancer lock before changing the configuration; a mismatch stops the apply. The row must still be the same tenant balancer of the project (`lbReadAgain`), and the project is read again before the save. With HTTP rules or cookies before or after the change `expected` is required; `lbHTTPAdds` finds new ones, which need the offer of the row's own provider (`lbHTTPOffered`, asked under the lock and again before the save); `lbHTTPUncovered` wants a certificate valid now for the host of a new HTTPS rule or redirect; `pve.LBHTTPFits` checks the size with every pending certificate issued. |
| `RenderHAProxy`, `lbBackends`, `lbRenderHTTPRules`, `lbRenderCookie` | `internal/cloud/pve/lb.go`, `lbhttp_render.go` | Both appliances render the same ordered host and raw-path rules before the default pool. Redirects and fixed responses use serverless HTTP backends, so they cannot bypass an earlier forward rule. Invalid stored policy renders no config; a listener without resolved certificates stays closed. Cookie affinity uses the same member token on both appliances, tied to the pool and member stamp. Without rules or cookies, the config is unchanged. Stable pool and server names preserve member state at reload; `option redispatch 1` retries refused connections on another member. |
| `Service.PushHAProxy`, `HAProxyServing`, `SetVMInboundPorts`, `LBHealth` | `lb.go` | Install if dpkg does not report the packages installed, which it does at first boot on an image that carries them (`debian-13` and `ubuntu-2604` from v0.20.0, `images/packer/scripts/lb-packages.sh`); a started install is logged with its reason (`lbReadyScript`: installed is asked before "a package manager runs", so an installed appliance is ready while apt runs; `ErrLBPackageBusy` only while dpkg is at work on a package of the appliance's own, asked again as the first step of each apply, `lbPkgGateHAProxy`); sshd masked by the install and by every apply (`lbNoSSH`); a certificate file made empty with mode 0600 before the agent writes into it (`lbCertPrepareScript`); `haproxy -c`, swap, enable if the unit is switched off, start if stopped, reload through the master socket in every case, then every `bind` must be a socket HAProxy listens on, or the old file goes back and nothing is recorded (`haproxyReload`, `lbServingFn`); before the reload the members' state is saved (`show servers state` to `/var/lib/haproxy/server-state`, which the config reads back; no file when HAProxy does not answer); the same listen check as a read, with the hash of the config file and, for a config with a TLS listener, the state of its certificate files in the same command; listener ports on the VM firewall (the sandbox entry's; a load balancer uses `SetLBRules`); `show stat`, with the listeners and members the running HAProxy does not hold |
| `Client.GuestStart`, `GuestRun`, `GuestWriteFile` | `internal/cloud/pve/agent.go` | Guest agent `exec` and `file-write`; only ever used on a VM with the `pc-lb-` tag |
| `PublicIPRepo.AllocateBeforeRow` | `internal/platform/project/publicip_pve.go` | A public address taken during the build, which `orphanIPs` must not read as a reused vmid |
| `Handler.pveCreateLBPair`, `lbBuildAppliance`, `lbPlugPairPublic` | `internal/platform/project/cloud_lb_pair_pve.go` | The pair (`ha`, default for a new balancer): quota for two servers and the address first, the VIP as an address of owner `lb:<id>` with its `FLOATING_IP` row written then (`lbOwnAddressRows`), two builds in spread group `lb-<id>`, on a `simple` zone the second pinned to the first one's node, and the first of a cluster's pair to its workers' (`pveAppliance.node`, `lbWorkersNode`); `net1` without `ipconfig1`, the VIP in its ip filter set; a public network that is an SDN vnet refused |
| `Handler.lbApplyPair`, `lbPairStatus`, `lbPushOrder`, `lbVMUnseen` | `cloud_lb_pair_pve.go`, `cloud_lb_pve.go` | An appliance missing from the VM list is gone only when its VMID is free (else `down`, out of sight); firewall and ip filter on both before keepalived; each appliance asked what it runs, both at once; keepalived, then HAProxy and the UDP service at once, per appliance, the standby first and an appliance keepalived never ran on last (it gets none in a pass in which an appliance keepalived runs on refused its keepalived push), each when its hash differs or the service does not run its config (a stopped one is started); an appliance with no peer gets keepalived all the same and serves alone; HAProxy never before keepalived; a config an appliance refused goes to no other one in that pass and is logged without the guest's words; a paused appliance holds nothing; state read again after a push; a replace's planned switch waits for the peer's UDP members (`lbPlannedSwitch`, 30 s at most); an appliance that cannot take a push now holds it, the ones after it in the order wait with it for `lbHoldWindow` (`heldSince`), and the platform tries again by itself (`lbRetry`, also for a balancer on one VM and for a cluster's pair: six times, 20 s apart, which the row says in `lbRetrySays`, and one WARN line when they end with the change still waiting; the same retries follow a pass that started a stopped VM of a tenant's pair or got no answer from it, until the pair is whole, and a change that comes meanwhile begins them anew, `lbApplyAgain`); one INFO line per push taken and one WARN per push held or refused, with the reason's class; `ACTIVE` (also while an appliance that serves waits for a change: `up` with the reason, `lbAppWaits`), `DEGRADED` (one up, or both holding the address; the message names the cause and its remedy), `DOWN` (never while an appliance serves) |
| `Handler.lbPairHealth`, `lbCorrectRoles` | `cloud_lb_pair_pve.go` | `GET_HEALTH` of a pair: each appliance's role read at the call, an appliance that cannot be read listed as unreachable, the members asked of the appliance that holds the address now (of one that answers while none does), and the row's roles corrected by that read when they differ; the read's own mark "it cannot be reached", and the pass's two marks for an appliance it could not read ("its VM is stopped; starting it", "it does not answer"), are taken back by a later read that reaches the appliance and finds it serving (`lbUnreachable`; a pass's mark stays on an appliance that is behind a change), and a read that reaches none writes nothing |
| `Handler.pveLBReplace`, `lbReplace`, `lbReplaceStep`, `lbReplaceOrder`, `lbMayDestroy`, `lbCanBuild`, `lbEndReplace`, `lbTakeOut`, `lbPutIn` | `cloud_lb_pair_pve.go` | `REPLACE_APPLIANCES`: refused when a new appliance could not be built or while an appliance is hidden from the token (`lbUnreached`, asked again before each one is taken out), and stopped before an appliance whose host is down or does not answer leaves the row; per old appliance, one that is not up first and the holder of the address last, never one that serves while the other is not up, a planned switch (keepalived stopped), the VM destroyed, a new one built and waited for; the row's status stated again whenever an appliance leaves or joins it |
| `Handler.lbDestroy`, `lbDestroyVM` | `cloud_lb_pve.go`, `cloud_lb_pair_pve.go` | Delete of either kind: every VM tagged `pc-lb-<id>`, then the addresses (the VM's, or owner `lb:<id>`) and their `FLOATING_IP` rows. While an appliance (`lbUnreached`) or the VM of a failed build (`left` in the row, `lbLeftUnseen`) is neither listed nor its VMID free, the delete answers `409` and gives nothing back. A `left` VM that never got an address is a clone that was cut off and is not waited for (`lbOnlyCloned`). While any VM with the tag is on a host that is down (`lbHostDown`), or the build lock is held (`lbDestroyIdle`), the delete answers `409` and destroys nothing |
| `RenderHAProxyOn`, `LBListenerRules`, `LBVRRPRule`, `Service.SetLBRules` | `internal/cloud/pve/lb.go` | Binds on the VIPs; per listener `maxconn` and `timeout client`, per pool the health check and its figures, source-IP `stick-table`, PROXY v1 or v2 and the member timeouts; listener rules per (address, transport, source list) with at most 15 ports and 512 characters, plus the `vrrp` rule; the writer touches only its own comments |
| `RenderKeepalived`, `Service.PushKeepalived`, `PushPairHAProxy`, `ReadVRRPState`, `StopKeepalived`, `LBIfaces`, `SDNZoneOf` | `internal/cloud/pve/lbpair.go` | keepalived 2.3.x config and its files (sysctl, link-up drop-in, track and notify scripts), with the peer's address or, for an appliance that has none, a loopback one (`lbNoPeer`: its own master, its adverts reach no other appliance); the pair's own install line; state, HAProxy and VIP read back, with what the appliance's three config files hash to, whether its UDP service serves and, when the config has a TLS listener, whether its certificate files are in place; replaced binaries or libraries still in use by VRRP or UDP are reported and picked up on standby only (`RefreshStandby`); the planned switch; NIC names by MAC; a bridge's zone |
| `RenderLVS`, `lvsFiles`, `LVSHash`, `Service.PushLVS`, `RemoveLVS`, `LVSHealth`, `ParseLVSTable` | `internal/cloud/pve/lblvs.go` | UDP listeners of a pair: the config of a second keepalived (`--check`, unit `proxcloud-lvs.service`) that fills the kernel's IPVS table in NAT mode (`alpha`, `UDP_CHECK` with `PING_CHECK`, payload and required reply, `persistence_timeout`, `uthreshold`); the nftables table (UDP masquerade on the tenant NIC, a forward chain with policy drop, an input chain that drops a first UDP datagram IPVS did not take before its connection entry is confirmed, no tracking of TCP), the `vs.*` sysctls and the script that switches forwarding on only after the table is loaded and, when it found no table before (a start of the unit), empties the kernel's connection table right after the load; an apply that writes the files that differ (`lvsHave`), edits what the kernel's table holds differently from the config after the reload (`lvsset()`: keepalived writes no changed connection limit to a member that stays) and records a hash only when the IPVS table holds every virtual server as the config has it (`lvsdrift()`: scheduler, persistence, weight, limit); a member's first check at once (`warmup 0`); a drop-in that makes the unit part of `nftables.service`; removal with the last UDP listener; members' health from `/proc/net/ip_vs` |
| `lbUDPNeedsPair`, `lbAppliedHash` | `internal/platform/project/cloud_lb_pve.go`, `cloud_lb_pair_pve.go` | A UDP listener refused on a single appliance, by name; the row's applied hash over the HAProxy config and, with a UDP listener, the LVS config |
| `Service.AddIPFilterEntries`, `RemoveIPFilterEntries`, `SetIPFilterEntries` | `internal/cloud/pve/firewallsvc.go` | An ip filter set changed entry by entry, never dropped: a pair's VIP answers only while it is in both sets |
| `lbgw.Handler`, `CheckService`, `Split`, `Store` | `internal/cloud/lbgw` | `PUT /lb/v1/state` on the gateway listener: the cluster's credential (`lb@proxcloud!<id>`, SHA-256, rotate by minting again, revoke, last seen), a cluster's calls bounded before the body is read (`overLimit`: 30 at once and one more every 2 s per cluster id, kept per API process; over it `429` `TooManyRequests` with `Retry-After`, logged and audited once per cluster a minute), the protocol header (`ControllerTooOld`; protocol 2 from v0.11.1, additive), 64 KiB, each Service checked (TCP and UDP, UDP only for a protocol 2 controller, IPv4 only, node ports, source ranges) and its annotations read (`ServiceOptions` in `annotations.go`: the table of `proxcloud.io/lb-*` knobs, the only annotations that are read, the Events and the `ipMode` the answer carries; a Service's certificates by hash and the certificates the portal asked for, on top of the 64 KiB (`tls.go`, the `lbClusterTLS` row below); `Read`: an annotation with a value over 256 characters is not obeyed, and neither that nor the number of annotations refuses a Service; `Internal`: `proxcloud.io/lb-internal` alone fails closed, every value that is not a false boolean refuses the Service), the Services that are being deleted (`Request.Gone`, `Gone`, an addition within protocol 2: a uid and the annotations `GoneAnnotations` names, at most `MaxGone` = 50 a request, measured outside the 64 KiB, dropped for a protocol 1 controller, handed to the portal beside the state), refusals audited once per change; a refused credential logged with the cluster it claimed and the reason (`authenticate`, `denial`) and, for a known cluster's revoked credential or wrong secret, audited once per cluster and reason a minute (`auditDenied`); `/lb/v1/` to it, every other path to the CSI gateway |
| `Handler.LBClusterState`, `lbClusterPass`, `lbClusterDesired`, `lbClusterApply`, `LBReleaseCluster` | `internal/platform/project/cloud_lb_cluster_pve.go` | Refuses a suspended or deleting project; members only from the cluster's 16 worker addresses (`kamajiWorkerPart`); the state stored, a converge started only when the state changed, the balancer is not settled or the last look is a minute old (`lbPassDue`, `lbStateDigest`; the sync's pass always runs), in the background under `lbc-<clusterId>` and, for the apply, the balancer's `lb-<externalId>` (`lbLock`), both one-minute locks their holder extends while it works (`lock.ShedLock.HoldWork`): the pair built with the first Service, an address per Service (quota), listeners on that address, pools in mode tcp named by Service and node port, `RenderClusterHAProxy` (idle 1 h); a Service ready when the appliance that holds the address serves the config; a removed Service's address released once no appliance holds it (`loadBalancer.settled`), or kept for the cluster when the Service asked so (`lbCluster.Kept`, at most `lbgw.MaxKeptAddresses`; `lbClusterKeepGone` carries the Service's wish to the pass in `State.KeepGone`: what the controller says of a Service that is being deleted (`lbgw.Gone`, the object at its deletion) and, for a Service it names none for, what the state it left had): still allocated to the balancer, so in the quota and billed; a Service without an address that names a kept one in `spec.loadBalancerIP` gets it with no allocation and no quota asked, any other value is answered `LoadBalancerIPIgnored` (`lbClusterAddressEvents`); the tenant's `RELEASE_LOAD_BALANCER_ADDRESS` moves a kept address to the released ones (`lbClusterReleaseKept`, own project only); a tenant's edit or delete 409 (`lbClusterGuard`); the release revokes first, then the pair, its addresses, the row and the state A converge (`lbClusterConverge`) passes a second time, once, when the state stored meanwhile is not the one its pass applied. `lbClusterApply` saves the row twice in a pass that changes it: after `lbClusterDesired`, before the pushes (the Services, their addresses, `Kept` and `Releasing` as decided; a Service that was ready stays ready), and at its end (what the appliances serve). `lbAddressRows` then writes the `FLOATING_IP` row of each address the balancer holds that has none (`project.FloatingIPRow`, the row the provider sync makes of an allocation; `InsertIfAbsent`), and `lbReleaseVIPs` archives it with the address. |
| `Handler.lbClusterTLS`, `lbClusterTakeCerts`, `lbClusterCertNames`, `lbClusterPruneCerts`; `lbgw.CertRef`, `CertificateData`, `SecretHash`, `TLSSecretNames`, `CertProblem`; `controller.certificates` | `internal/platform/project/cloud_lb_cluster_tls.go`, `internal/cloud/lbgw/tls.go`, `cmd/lb-controller` | TLS on a cluster's balancer from the Secrets a Service names (`proxcloud.io/lb-tls-secret`, `lb-tls-ports`, `lb-backend-protocol`). The controller reads a Secret with a GET of one name in the Service's namespace, only type `kubernetes.io/tls`, and sends its name and the SHA-256 of its certificate and key; the answer lists the hashes the portal holds no certificate for (`needCertificates`) and the controller sends those Secrets once, in a second request of the turn, and only ones a Service of that turn names. The portal computes the hash itself, takes only a hash a Service of the request names, checks it with `pve.CheckLBCertificate` and seals it into `lb_certificates` under the owner `lbc:<clusterId>` (a refused one is a row with the reason and no blob); the state keeps hashes (`State.CertHashes` are the rows to keep). A Service whose TLS cannot be set up stays as the last accepted state had it (Event `InvalidCertificate`), or out of the state when it was never served; a TCP port that ends TLS is an `https` listener to an HTTP pool or a `tls` listener to a TCP pool with the rows' ids and files, delivered by `lbApplyCerts` as a project's certificates; rows nothing names go after a settled pass, all with the cluster. A portal of protocol 1 is sent neither such a Service nor a certificate (`protocol1`) |
| `lbgw.CertificateIDs`, `Handler.lbClusterProjectCerts`, `lbResolveCerts` | `internal/cloud/lbgw/tls.go`, `internal/platform/project/cloud_lb_{cluster_tls,certs,pair_pve}.go` | Protocol 2 forwards `proxcloud.io/lb-certificate` on the Service, including one made by Gateway Fabric. The credential selects the project. Admission and apply both check `certContent`. The accepted state protects pending ids from deletion. The balancer records desired Services by project id in `cluster.projectCerts`. Each appliance records confirmed files by Service UID and port in `appliances[].tlsBindings`. Only project certificates include ids there. Secret ids still resolve under the cluster. Renewal pushes the new files to the pair, not to Kubernetes. |
| `lbClusterRoom`, `lbClusterTurns`, `Handler.lbClusterAdmit`, `lbClusterRoomLock` | `internal/platform/project/cloud_lb_cluster_{pve,tls}.go` | The room of a cluster's balancer: 16 certificates and a 45 KiB config. One order hands it out: every Service that serves as it serves, then the changes of those Services, then Services without an address, each group in the balancer's order. A turn gets room only beside all that has room already. The PUT uses it on the request and holds a change that does not fit (`TooLarge` warning, the Service stored as it is served). The pass uses it on the stored state. Both decide under one lock per cluster, and a pass whose state is no longer the stored one changes nothing. |
| `controller.turn`, `readService`, `readNodes`, `gateway.put` | `cmd/lb-controller` (second binary of the `proxcloud-api` image) | A cluster's load balancer controller, next to its control plane: each turn the full list of Services and Nodes through the admin kubeconfig (a turn every 10 s, or with `-watch`, chart 0.1.19, a second after a change: the row below), the finalizer `proxcloud.io/load-balancer` before a Service is sent, the whole state PUT with the cluster's token, a Node sent from its first turn Ready on and then while it exists, every node at the controller's own first turn (`readNodes`), `status.loadBalancer.ingress` written when the Service is answered ready (the ipMode the portal answers), one Event per change, the portal's Events for the annotations and upstream's (`UpdatedLoadBalancer`, `UnAvailableLoadBalancer`, `SyncLoadBalancerFailed`, `DeletingLoadBalancer`, `DeletedLoadBalancer`); a Service the accepted state no longer has loses the finalizer. Members by upstream's node rule (exclusion label read as a boolean, the autoscaler's taint) and, per Service, by its node selector annotation (`parseSelector`, `selects`); the annotations of the prefix `proxcloud.io/lb-` are sent as they are (a value over 256 characters cut), and no other annotation. Every turn sends the whole request, and the request of protocol 1 only after an older portal's `400` or `413`. A Service that is being deleted and still held is left out of the state and named in `gone` with its keep-address annotation as the object has it, the value without the spaces around it and 8 characters at most (`GoneAnnotations`; at most 50 a request; a request with one is always sent, and a Service is let go only after a request that named it); a portal that refuses the field (`400`), or that measures it with the state and answers `413`, gets the request without it in the same call. A `401` is not said on the Services while it is younger than `authGrace` (2 min: a rotated credential reaches the Secret volume with the kubelet's next sync); the turn fails and the next reads the token again. Owned: class `proxcloud.io/lb`, or no class with `-default` |
| `drainWebhook`, `WorkerDrains`, `LBDrainWait`, `lbDrainReceipt` | `cmd/lb-controller/drain.go`, `internal/cloud/{kamaji,lbgw}`, `internal/platform/project/cloud_lb_drain.go`, `deploy/mgmt-cluster/worker-drain` | Optional standalone management webhook, no Kubernetes API access. Initial ProxmoxMachine DELETE → cluster-authenticated `POST /lb/v1/drain` → up to three seconds of read-only polling for the exact deleting Machine and an uninterrupted drain confirmed by both appliances' TCP/UDP apply and serving checks. No API reentry, mutation or veto. The API server ignores failure after five seconds. |
| `controller.drainHints`, `kamaji.Service.WorkerDrains`, `lbDrainWorkers` | `cmd/lb-controller`, `internal/cloud/kamaji`, `internal/platform/project/cloud_lb_cluster_pve.go` | A cordon prompts a state PUT with optional readiness hints, including ready local endpoints from EndpointSlices. The portal checks the credential's cluster for deleting worker Machines. `State.DrainMembers` narrows the addresses by Service only when another selected worker can serve. Admission reserves space for the full pools. The final render narrows them without changing the stored selector or blocking Machine deletion. A portal that refuses the hints gets the previous request format. The narrowing counts for 90 seconds after the last PUT (`lbDrainMembers`, `lbDrainExpire`): a silent controller cannot keep a pool narrowed. A pass reads it again before each appliance's push (`lbDrainLate`), so a removal stored during a pass need not wait for the next one: it narrows the pools the pass began with, only if the rest of the state is unchanged. One stored between the two pushes reaches the holder before the standby. One withdrawn before the holder's push does not reach it. Such a pass is not settled and asks for the next one itself. If the holder took a late removal that was then withdrawn, it can restore the exact admitted HAProxy and UDP configuration (`DrainRestoreHash`) without waiting for a busy standby. While a turn reads EndpointSlices the controller also watches them (`watchEndpoints`). |
| `controller.run`, `changed`, `follow`; `kamajik8s.Client.WatchServices`, `WatchNodes`, `WatchSecret`, `watch`, `stream` | `cmd/lb-controller`, `internal/cloud/kamajik8s/watch.go` | When a turn comes. With `-watch`: a raw watch over HTTP on the repo's own client (no informer, no cache) of all Services, all Nodes and, by name (`fieldSelector=metadata.name`), each TLS Secret a Service of the last turn names, at most 16 (`follow`). A watch is only a trigger: an event that is not a bookmark, and every end of a stream, asks for a turn (`changed`), and the turn lists everything. `run` takes the turn 1 s after the first of a burst (debounce), at the latest when the state last sent is 30 s old (resync), and after `-interval` (10 s) while the last turn left something open (`controller.open`: the portal builds, a certificate is asked for, a write failed) or failed. `turn` does not send a state equal to the one the portal last answered before the resync: that answer stands for it, and the rest of the turn runs as after a send. A state that changed is sent once more after `-interval` (`controller.again`), since the portal answered it before its pass ran. `stream` asks for 300 s with bookmarks, decodes of an event only its type, `metadata.resourceVersion` and a Status code, resumes at the last resourceVersion, starts anew after `410 Gone` (status or ERROR event); `watch` waits 1 s between streams, doubling to 30 s after a stream in which the server said nothing; the stream has no overall time limit, and one that outlives its 300 s by 30 s is given up. Without `-watch` (charts 0.1.17, 0.1.18): a turn every `-interval`, the same send rule |
| `Client.PatchService`, `PatchServiceStatus` | `internal/cloud/kamajik8s/client.go` | Merge patches of a Service (its finalizer, at the read resourceVersion) and of its status subresource |
| `LBController`, `LBValues`, `ChartHasLBController`, `LBGatewaySecretName`, `Service.EnableLBController`, `SetChartVersion` | `internal/cloud/kamaji` | The chart's `loadBalancer` block (from 0.1.17) and the controller's Secret; enable in one Application apply keeping a cluster's mode; a bump sets the portal's image (`Config.LBControllerImage`); a cluster whose controller runs another image is behind although its chart is the provider's (`Config.LBControllerBehind`, `ClusterPin.Behind`, the tenant row's `lb_controller_update`), read from the Application and never from the cluster; a cluster with a controller never moved below 0.1.17 (`validateAddonChartTransition`) |
| `Handler.kamajiLBGate`, `lbControllerSecret`, `EnableClusterLB` | `internal/platform/project/cloud_lb_cluster_pve.go`, `cloud_kamaji_create.go` | The gates of a controller (gateway store, URL, image, chart, own workers, the provider's load balancer on a public network the project may use), the first missing one named; a new cluster that passes gets the credential and default mode, an existing one the operator's class-only enable (`POST /admin/service/{id}/k8s-clusters/{clusterId}/load-balancer`) |
| `LBMode`, `Handler.lbClusterView`, `ClusterLBView`, `kamajiClusterLoadBalancerView` | `internal/cloud/kamaji/values.go`, `internal/platform/project/cloud_lb_cluster_pve.go`, `internal/platform/admin/kamajiclusters.go` | What the consoles show: the mode read off the values (`load_balancer` on the cluster row, `loadBalancer` in the operator's cluster list); the controller's minted and last-seen times, the protocol it named at its last call next to the portal's (`Credential.Protocol`, written by the gateway with the last-seen time and at once when it changes; `controllerProtocol`, `protocol`), the certificates its Services end TLS with (`LBClusterCertView`, public fields of the cluster's rows) and the cluster's balancer row with the addresses it keeps (`cluster.kept`), for the tenant (`GET_LOAD_BALANCER`, own project only) and the operator (`GET …/k8s-clusters/{clusterId}/load-balancer`, the cluster's own Kubernetes provider only); no token |
| `PublicIP.OwnedByLB`, `orphanIPs`, `ReleaseIfUnchanged`, `trafficTaps` | `publicip_pve.go`, `internal/cloud/syncjob/pve_meter.go`, `publicip_inventory.go`, `internal/cloud/metrics/pve.go` | A VIP is never an orphan of the VM inventory; a pair's traffic is one counter per (appliance, balancer) |

## C4.2b VPN app scope and lifecycle

The app offer is off by default for each VPN bundle. The project app handler admits only trusted VPN hooks; it resolves the attachment and selected NETWORK rows against live PVE ownership and zone identity. The app lock precedes the SDN lock when both are needed. Create and settings revalidate before committing, and the network delete and subnet removal paths protect both desired and last-applied IDs. The runner freezes one scope per run, narrows existing guest flows and PVE allows first, and advances the applied scope only on a successful checkpoint. Drift rereads rows by ID; a CIDR reused by another network is not the old target.

Ordinary VM jobs create and meter the appliance. Guest work checks pool and recorded VM UUID. Tailscale status is projected to a bounded view, not raw guest output; sign-in is a distinct manage-only operation and its link is never persistent. Headscale renews its dedicated certificate through the existing delivery path with no route or credential change; the guest checks the served leaf and chain before accepting the pair. DNS readiness and per-route policy are separate checks. Sealed app diagnostics and generated logins use the audited reveal surface.

Suspension fences guest work before pausing VMs. Teardown releases only verified app-owned resources and keeps the address reserved while DNS release is pending. An older API can still read the ordinary SERVER rows but does not provide new app guards or certificate delivery. The [operator guide](../../cloud-integration.md#downgrade-with-vpns-installed) describes the rollback limits; the [nested drill](../../../test/e2e/vpn-drill.md) checks live traffic while changing API versions.

## C4.2 VM firewall, default security group and public IPs

| Symbol | Location | Role |
|---|---|---|
| `Service.CreateServer` | `internal/cloud/pve/write.go` | Clone, configure, resize, firewall, start. For a static-IP server or load balancer appliance, write the provider's optional `config.guestDns` to `nameserver` only if the clone has none. Appliances also get `ciupgrade=0`. |
| `Service.WhenFree`, `Busy`, `ErrStayedBusy` | `internal/cloud/pve/busy.go` | Repeats a build step on the same VM while a lock or an unreachable node refuses it, until the build's time ends or the node has not answered for 3 minutes. Not for a seed claim that a dead process left |
| `PVEGuestDNS`, `Client.GuestDNS`, `Client.SeedDNS` | `internal/platform/externalservice/proxmox.go`, `internal/cloud/pve/seed.go` | The provider parses an ordered IPv4 fallback; the VM's stored `nameserver` (else node DNS) supplies static NoCloud seeds and filtered egress, as on PVE's native cloud-init drive. DHCP keeps its existing path. |
| `NetworkSpeeds`, `Repo.Speeds` | `internal/platform/project/server_speed.go`, `internal/platform/pveflavor/pveflavor.go` | Resolve a UUID-scoped server override first, then the flavor tag against managed speeds, including deleted flavors. A provider with neither managed flavors nor overrides needs no additional Proxmox read. |
| `newServerNIC`, `NewNIC`, `speedParams`, `StampNetworkSpeed` | `internal/cloud/pve/netspeed.go` | Set per-card rates at create, import, attach and resize. Full and sampled inventories use the current config already read; action refreshes and create readbacks ask for `current=1` to report only rates in force. |
| `ReconcileNetworkSpeeds`, `Service.ApplyNetworkSpeed`, `Service.HoldServer` | `internal/platform/project/server_speed_pass.go`, `internal/cloud/pve/netspeed.go`, `media_lifecycle.go` | The sync compares the cards it has just read with the wanted speed. It writes only servers that differ, one at a time, each within 30 seconds and under the server's admission lock, where it reads the project again (suspended, detached or gone: no write). Each try reads pool, UUID, digest and a worker's power state again; only a refusal for the digest starts another (three at most). A waiting change that is not the portal's own stays. `speedBeforeStart` does the same after a restore or rollback, and never keeps the server from starting |
| `NetworkSpeedServers` | `internal/platform/project/server_speed_count.go` | Servers per managed flavor, overrides, and how many still differ from their wanted speed, for `GET /admin/flavors` |
| `getNetworkSpeed`, `putNetworkSpeed`, `SetServerSpeed`, `InheritServerSpeed` | `internal/platform/admin/networkspeed.go`, `internal/platform/project/server_speed.go` | Operator-only read from the resource row and policy. Writers share server admission and verify live identity. An override is saved before apply; inheritance removes it only after readback. `SetNetworkSpeed` updates observation keys on the same UUID. Policy changes are audited as `UPDATE_NETWORK_SPEED`. |
| `ReconcileServerSpeedRecords`, `dropProjectRows` | `internal/platform/project/server_speed.go`, `internal/platform/project/teardown.go` | The provider sync removes obsolete `server_network_speeds` records only with VM absence or replacement proof. Teardown removes project-scoped records. |
| `nicFirewallParams`, `extraNICKeys` | `internal/cloud/pve/firewallsvc.go:193`, `:211` | `firewall=1` on every NIC; drop every cloned NIC beyond `net0` and its `ipconfigN` |
| `vmFirewallOptions`, `applianceFirewallOptions` | `firewallsvc.go` | `enable=1 ipfilter=1 macfilter=1 dhcp=1 policy_in=DROP`; a load balancer's appliance (tag `pc-lb-<id>`, fixed addresses on both NICs) gets `dhcp=0`; no `policy_out`, so a NIC change keeps the server's outbound policy |
| `DenyEgress`, `AllowEgress`, `EgressResolvers`, `ReadEgress`, `EgressTarget` | `internal/cloud/pve/egress.go` | The outbound filter: `proxcloud:egress` rules (UDP and TCP 53 to the server's resolver) then `policy_out=DROP`; back: `ACCEPT` then the rules go. Only these and `CreateServer` write `policy_out` |
| `pveSetEgressPolicy`, `ReconcileServerEgress`, `stampServerEgress` | `internal/platform/project/cloud_egress_pve.go` | `SET_EGRESS_POLICY`, the record (`server_egress_policies`), the sync's per-server check and repair (stale records are deleted by project, VMID and UUID), the row's `egressPolicy` / `egressEnforced` |
| `Service.SecureVM` | `firewallsvc.go:257` | `ipfilter-netN` = the vnet's subnets for each NIC on a tenant vnet, then the VM firewall options |
| `Service.SetIPFilter` | `firewallsvc.go:295` | Makes an ipfilter set hold exactly the given CIDRs; a changed set is dropped and rebuilt (fail closed) |
| `defaultGroupRules`, `EnsureDefaultSecurityGroup` | `firewallsvc.go:351`, `:361` | Project `default` group: ingress from `cidrPool` only (other tenants are already dropped by the isolation rules) |
| `Service.ServerSecurityGroups` | `firewallsvc.go:386` | Resolve the user's group names or ids to owned groups; none given means the default group |
| `Handler.cloudGet`, `Service.ReadServerAttachments` | `internal/platform/project/cloud_writes.go`, `internal/cloud/pve/vm_inventory.go` | Server detail only: after the ordinary row refresh, read configured NICs and firewall rules from Proxmox. Check the VM's UUID and group ownership; return `unavailable` when a value cannot be verified. Do not write attachment IDs to the row. |
| `pvePublicNetworkAction` | `internal/platform/project/cloud_network_pve.go` | `ATTACH_PUBLIC_NETWORK` / `DETACH_PUBLIC_NETWORK` on a server |
| `PublicIPRepo.Allocate`, `allocatePublicIP`, `pickPublicIP` | `internal/platform/project/publicip_pve.go:75`, `:101`, `:125` | Lowest free address of the network's pool; insert with primary key `serviceId/networkId/ip`, retry on a duplicate |
| `Client.ManagementBridges` | `internal/cloud/pve/cluster.go:85` | Bridges carrying a node's own IP or gateway; a public network on one is refused |

Invariants:

- A server must sit on one of the project's own networks. The template's NIC is
  replaced by `net0` on the tenant vnet; any other cloned NIC is removed, so a
  template made from a VM with a public NIC cannot hand out that VM's bridge or
  ipfilter. A clone also inherits the source's firewall rules, so they are cleared before
  the chosen groups are added.
- The firewall is configured **before the first boot**. If adding a group or
  `SecureVM` fails, the VM is destroyed rather than started open.
- A NIC on a bridge that is not a tenant vnet gets an empty ipfilter set, which
  drops its IPv4 egress until the public IP pool pins an address to it.
- Public attach order: quota check (`floatingIps`), allocate, `SecureVM`,
  `ipfilter-net1` = the address `/32`, then plug `net1` with `firewall=1`. Detach
  empties the ipfilter set first, unplugs, and only then returns the address.
  Server delete and project teardown release the server's or project's addresses.
- A public NIC takes the default route: a static `net0` loses its gateway while one is
  attached, because replies from the public address must not leave through the overlay.
  The guest picks up `ipconfig1` and the route change at its next boot, so attach and
  detach answer `rebootRequired: true`.

## C4.3 Quota enforcement

| Symbol | Location | Role |
|---|---|---|
| `pveQuotaLimits` | `internal/platform/project/cloud_quota_pve.go:40` | The project's quota, else the provider default (`config.provisioning.quota`) |
| `Handler.enforcePVEQuota` | `cloud_quota_pve.go:49` | Gate a demand against the limits |
| `checkPVEQuota` | `cloud_quota_pve.go:70` | The pure gate: reads usage only for limited keys that are requested; a usage read error returns 503 |
| `Handler.pveQuotaUsage` | `cloud_quota_pve.go:103` | Sums the project's cache rows on the provider: servers, vCPUs, RAM, networks, volume GB |
| `pveResizeDemand` | `internal/platform/project/cloud_writes_pve.go:591` | Resize demand = new flavor minus cached flavor for vCPUs, RAM and boot disk |
| `Handler.enforcePVEGPUQuota` | `cloud_writes_pve.go:605` | GPU quota per model; a resize frees the replaced flavor's GPUs first |
| `kamajiEnforceQuota` / `kamajiSiblingGap` | `internal/platform/project/cloud_kamaji_create.go` | Kubernetes worker quota: rows and `prev`, plus the sibling clusters' requested workers (`ListClusterValues` less their worker rows), read and written under `kamajiPlaceLock` |
| `HoldCreate`, `RegisterCluster`, `ConfirmCluster`, `LookupClusterLifecycle` | `internal/cloud/kamaji/registration.go`, `internal/cloud/cluster_lifecycle.go` | A global cluster-name lock covers legacy and registered creates. Registered IDs stay reserved in history. An opted-in cluster reserves its row before its marker. Direct creation responses bind the marker, Application and Secret UIDs. Publication and the GPU reservation handoff share a transaction; inventory cannot adopt an uncertain generation. `WorkerReleaseGuard` blocks release on worker holds or lookup errors. |
| `DeleteClusterRow`, `resumeCluster`, `finishCluster` | `internal/cloud/kamaji/delete_registered.go`, `release_registered.go` | Under the Application lock, validate target and ownership and check worker holds. Commit intent, require drained CSI, and recover acceptance from the operation finalizer. The queue and row sweep verify complete control plane and VM inventories; receipt precedes conditional marker deletion. |
| `registeredInfrastructure`, `ArchiveClusterReleaseTx` | `internal/platform/project/cloud_kamaji_registered.go`, `internal/cloud/cluster_delete.go` | Recheck gateway ownership, VM census and token revocation. After marker absence, retire all same-generation address reservations and archive the original row together. Disabled cleanup carries the observed UID and target, skipping held rows without stopping sibling refreshes. |
| `expectedNodeGroups` / `nodeGroupBaseline.unchanged` | `internal/platform/project/cloud_kamaji_expected.go` | `SET_NODE_GROUPS` optionally compares the customer's last read with desired group settings from the live Application before quota reservation and again inside the Application lock. Runtime replica counts and placement do not invalidate a plan. |
| `kamajiSettleGPUs` / `kamajiKeepGPUs` | `internal/platform/project/cloud_kamaji_gpu.go` | For new GPU groups and higher counts or maxima, `kamajiGPUOffer` reads the Kubernetes offer and GeForce switch together under the placement lock and calls `requireOffer`. New groups get a mapping, driver image and taint. Existing groups keep their live settings. |
| `Handler.kubernetesGPUChecks` | `internal/platform/admin/kubernetesgpus.go` | Six rows of Test connection and of the setup status: what is missing before a customer can make a node group with GPUs, by the reads that a request is judged by |
| `Handler.externalServiceGPUNodeGroups` / `keepSwitches` | `internal/platform/admin/externalservicemut.go` | `config.cluster.gpuNodeGroups` written alone and only where it is absent, for installer stage 60; a save keeps the switches of `switchConfig` that it did not change as the locked row has them |
| `KubernetesGPUACLs` / `Client.KubernetesGPURights` | `internal/cloud/pve/access.go` | The rows on a mapping that let the portal give a cluster's token the cards (written by the managed-services script and installer stage 10), and which of them are missing |
| `Handler.gpusUsed` / `kamajiHoldGPUs` | `internal/platform/project/cloud_kamaji_gpu.go` | GPUs of a project over all locations: rows, reservations, node groups at their maximum; the check and the hold of a node group, under `gpuQuotaLock`. A restore and a rollback take the same lock (`holdGPUsBack`) |
| `kamajiPendingGPUs` / `Service.GPUPools` | `internal/platform/project/cloud_kamaji_placement.go`, `internal/cloud/pve/gpu_kubernetes.go` | The cards promised to workers that have none yet, counted against the same read of the VMs as the cards in use |
| `platformlife.Store.NodesGetGPUs` | `internal/platformlife/capmox.go` | Whether the CAPMOX build that a Kubernetes provider's nodes are made with attaches cards: by the platform's installed BOM, else by this release's |
| `kamajiApplyPlacement` / `kamajiOneNode` | `internal/platform/project/cloud_kamaji_placement.go` | Places workers across nodes with room, or pins them to one node in a `simple` zone. Checks that a new clone can find its template on that node even when replica counts stay the same. |
| `Service.ReplaceMachine` / `checkReplacementTemplate` | `internal/cloud/kamaji/progress.go`, `node_images.go` | Before deleting a worker on a pinned node, checks the clone source of its live MachineSet. An older revision that is already scaling down needs no clone. |
| `Handler.SpreadClusters` | `internal/platform/project/cloud_kamaji_placement.go` | The clusters whose workers are on several nodes of a `simple` zone, for the operator's cluster list |
| `kamaji.Announcers` / `Service.SetFixedNodesAnnounce` | `internal/cloud/kamaji/values.go`, `service.go` | The node groups that answer for a customer cluster's own MetalLB addresses, when its owner chose the fixed ones |
| `BootstrapProxmoxOnto` | `internal/platform/project/bootstrap.go` | Pool, default security group, binding; writes no quota (`pveQuotaLimits` applies the provider default live to a project without its own) |

Keys: `servers`, `vcpus`, `ramMb`, `diskGb`, `networks`, `floatingIps`, plus the
`gpu` map. Sandbox keys (`sandboxes`, `sandboxVcpus`, `sandboxRamMb`, `sandboxGpus`) live on the same
document but follow C4.5: an absent one falls back to the sandbox provider's default, never to unlimited. The security
group limits (`securityGroups`, `securityGroupRules`) live there too and are resolved key by key
(`ExternalService.SecurityGroupLimit`: project, provider default, then 10 and 100; never unlimited); they do not make a
document a Proxmox quota (`hasPVEQuota`). Their gate is `Handler.securityGroupLimited`: a live count
(`pve.Service.SecurityGroupUsage`) under an advisory lock per project, held until the Proxmox write returns, in the
tenant's group create, `ADD_RULE` and `UPDATE_RULE` only. A key absent from a non-empty quota is unlimited; with no project quota
and no provider default, everything is unlimited. `floatingIps` usage is counted
from the `pvePublicIp` table, not the cache.

| Gate point | Demand |
|---|---|
| Server create | `servers 1`, flavor vCPUs and RAM, root disk (the user's root size when given) |
| Server resize | `pveResizeDemand` (shrinks count as 0) |
| Runner pool preview / create / edit | `runnerDemand` reserves `max × flavor` once, including while paused. Preview checks only. A positive edit delta goes through the same project/provider quota lock. |
| Volume create / extend | Size or growth, plus the same amount for each customer snapshot of the server. |
| Volume attach | Volume size per customer snapshot of the target server. `holdPVEQuotaIncrease` reserves this even on a disabled provider; the volume itself already counts. |
| Network create | `networks 1` |
| Public IP attach (new address) | `floatingIps 1` |

```mermaid
flowchart TB
  classDef impl fill:#e6f4ea,stroke:#1e7e34,color:#0b3d1a

  start["create / resize / attach request"]:::impl
  limits["pveQuotaLimits<br/>project quota, else provider default"]:::impl
  any{"key limited and requested?"}
  usage["read usage<br/>cache rows or pvePublicIp"]:::impl
  err["503 usage unavailable"]:::impl
  cmp{"used + demand > limit?"}
  deny["409 Quota exceeded"]:::impl
  ok["proceed"]:::impl

  start --> limits --> any
  any -->|"no"| ok
  any -->|"yes"| usage
  usage -->|"read error"| err
  usage --> cmp
  cmp -->|"yes"| deny
  cmp -->|"no"| ok
```

### GitHub runner admission and scale-set bridge (no production worker)

```mermaid
flowchart LR
  classDef impl fill:#e6f4ea,stroke:#1e7e34,color:#0b3d1a
  classDef planned fill:#f2f2f2,stroke:#8a8a8a,stroke-dasharray:5 5,color:#555555
  api["Project manager"]:::impl --> preview["preview: flavor and quota only"]:::impl
  api --> gate["RunnerGate: fail closed when absent"]:::impl
  reviewed["Reviewed S0–S4, OCI pin, import + linked smoke"]:::impl --> gate
  operator["Admin runner preparation"]:::impl --> prepare["SDN lock and apply guard: create missing runner pool and network"]:::impl
  prepare --> provider
  provider["Current PVE identity, store, firewall and SDN"]:::impl --> gate
  app["Dedicated organization proof and private group"]:::impl --> gate
  gate --> pool["runnerWrite: pool, quota row and audit in one commit"]:::impl
  pool --> controller["Default-off controller: reviewed admission + isolated leases"]:::impl
  gate -->|"networkId: S4 per address mode"| net["Project network, held by the pool"]:::impl
  net --> pool
  net --> ipam["pvePublicIp: address owned by the slot, none with DHCP"]:::impl
  controller --> listener["Listener lease: private scale set, persist, ACK"]:::impl
  listener --> sdk["GitHub Actions scale-set SDK (pinned)"]:::impl
  listener --> hold
  pool --> hold["ReserveRunner: placement lease, quota lock, site and pool caps"]:::impl
  hold --> slot["runner_vm: STARTING through REMOVING hold capacity"]:::impl
  slot --> reconciler["Internal ReconcileRunnerVM: gated, stopped linked clone"]:::impl
  reconciler --> pve["Private runner template → proxcloud-runners"]:::impl
  reconciler --> gone["Release only after identity and disk cleanup are proven"]:::impl
  pve -.-> worker["Qualified network, boot and one-job credential"]:::planned
```

`Store.WithListener` holds a separate lease per pool around the SDK session.
`Store.persistMessage` stores the message ID and job events in one transaction
before acknowledging the message. A pending acknowledgement is retried before
polling again. Empty polls leave the existing statistic and cursor unchanged.
The SDK adapter uses a freshly verified binding matching every stored authority
field; database fences still use the original snapshot. After an interrupted
set create, a scoped list with no matching name permits the pending flag to be
cleared under the listener lease. Collisions are reported, never adopted or
removed automatically.

A job's bill needs two times from GitHub's events: `runnerAssignTime` at the
start, `finishTime` at the completion. `startClock` keeps the start only if it
lies before `ClockProvenUntil`, the end of a review that measured S1(l) on every
node; `endClock` joins the completion to it, also after that end or a restart.
Both accept GitHub's clock up to two minutes away from the portal's.
`Store.archiveJob` writes the total in the transaction of the message.

For display only, `Pool.Apply` keeps the repository, result and wait of a job, and
`ReconcileRuntime` adds the disk counters of each status that proved the VM's identity
(`Job.observeIO`; a gap, a reset or a late first sample makes the total unknown). The listener
stores the `Shortage` of its last pass on the pool, from `qualifiedRunnerSite.resolve` or
`Store.ReserveOne`.

`runnerCallback` moves the project's pools of the same installation to the new
grant revision (`Store.Regrant`) in the transaction that saves the grant. When a
drain or removal is refused, `leaveRunnerSet` asks GitHub as the App. Only a
confirmed missing installation and a pool without slots let `Store.AbandonSet`
drop the set; a system audit event keeps its ID.

With the controller switch on, pools in the ledger and no admitted site,
`ConfigureRunnerCleanup` attaches a gate without sites. The same controller then
enforces host deadlines and finishes drains and removals; every reservation,
boot and mint is refused.

## C4.4 Billing rating path

| Symbol | Location | Role |
|---|---|---|
| `MinutelyChargeSpec` and siblings | `internal/platform/scheduler/scheduler.go:20` | Charge crons (minute, hour, month) |
| `nativeProvider.Charge` | `internal/platform/billingprovider/billingprovider.go` | Persist fixed-cutoff per-profile native billing work on the writable PostgreSQL primary; no broker dispatch |
| `chargeCycle` | `internal/platform/billingjob/billingjob.go:326` | The cycle of a pass: a minute or hour pass on the 1st at 00:00 closes the month before |
| `Service.Charge`, `ChargeProfileByID` | `internal/platform/billingjob/billingjob.go:56`, `:104` | Per active billing profile |
| `Service.chargeBillingResource` | `billingjob.go:128` | Per provider: resolve resources, select plans and rules, rate |
| `Service.billingResources` | `billingjob.go:252` | Every active project of the profile bound to the provider |
| `GetBillingResources`, `stampResourceValues` | `internal/cloud/billingresource/billingresource.go:26`, `:55` | Cache rows to billing resources via the type registry; stamps region, service id, createdAt |
| `MergeServerAddons`, `settleAddons` | `internal/cloud/server_addons.go` | A server's snapshots and protection live in its row's data. Every write of a stored server row settles them under the row lock: one that was on the row is live there or archived as a `SERVER_ADDON` history row, never both, never neither; a late writer cannot end what began after its read, nor bring back what ended. A running protection keeps the start its row holds whatever the VM's tag says; one seen after its end is a new one |
| `GetArchivedBillingResources` | `internal/cloud/billingresource/billingresource.go` | History rows of the cycle to billing resources with their end, so the last interval is billed. A `SERVER_ADDON` row goes to the server provider, which makes that add-on's line only |
| Registry | `cmd/api/main.go` (`billingRegistry`) | Server (with its snapshots and protection), volume, floating IP, image, K8s cluster, DB cluster, bucket, share, sandbox, sandbox snapshot, function. A load balancer bills as the VM, disk and address it is made of |
| `FunctionProvider.GetBillingInformation` | `internal/cloud/billingresource/function.go` | `function` unit charged by its running intervals: `chargeFrom` = the interval's start, `variableRate`, the ended intervals as `earlierInterval` resources, not eligible until a start is seen serving, nothing for an interval that ended before the cycle; a stale sandbox provider's function time is written off in `Service.billingResources` |
| `BaremetalProvider.GetBillingInformation` | `internal/cloud/billingresource/baremetal.go` | `instance` unit of a rented physical server, `is_bareMetal` true, charged in every state |
| `metal.CloudRows` | `internal/platform/metal/resource_row.go` | `WriteRow` inserts the `BAREMETAL_SERVER` row in the transaction of a verified delivery, `EndRow` archives it in that of the first authorized return. Both are safe to repeat |
| `ServerProvider.GetBillingInformation` | `internal/cloud/billingresource/server.go:34` | `instance` unit (flavor, GPU) plus `instance_traffic` unit; not billed in DELETED, ERROR, UNKNOWN, BUILD |
| `SelectPricePlansForService`, `ApplicableRules` | `internal/platform/pricing/planselect.go:46`, `:60` | Profile plans plus public plans for the provider, filtered by time unit |
| `TaxTable` (`ForProfile`, `ForBill`) | `internal/platform/billing/taxrates.go` | The one place that picks tax rates: the profile's tax settings, else automatic; an issued bill keeps the rates stored on it at the send |
| `ChargeBillingResources` | `internal/platform/pricing/charge.go:37` | Under the profile lock: current bill, created on demand (never by the pass closing the month), rate each resource, adjustments, save |
| `Engine.ApplyPricePlanRules` | `internal/platform/pricing/engine.go:30` | Filters, tiers, modifiers per rule |
| `SaveChargingToBill`, `ownApplied`, `getTimeUnitsDiff` | `internal/platform/pricing/bill_build.go:35`, `:199`, `:275` | Bill item upsert; each time unit capped on its own rules (applied rules tagged with their time unit) once another time unit has charged the item; units elapsed since the last rating, or since the start of the resource's running interval when it reports one |
| `Service.billAdjuster` | `billingjob.go:165` | Savings-contract discounts and price-adjustment rules after rating |
| `Service.MoveProject`, `MoveOrganization`, `settleMove` | `internal/platform/billingjob/stopped.go:311`, `:364`, `:422` | A change of who pays, in the write's transaction under both profile locks: the profile left charged up to the change (a stopped project: up to its stop), the profile joined started at it, the time of the change kept on the project (`billingPayerSince`), and the month's traffic split at it (the trigger of `metrics.Repo.EnsurePayers`). `MoveOrganization` moves every project of the organization with no profile of its own; the operator surfaces reach it through `project.Handler.MoveOrganizationBilling` (the hold onto a profile that cannot pay) |
| `Service.ChargeStoppedProject`, `pricing.ChargedUpTo` | `internal/platform/billingjob/stopped.go:146`, `internal/platform/pricing/bill_build.go:254` | The deletion job's last charge of a project, up to the end of the unit it stopped in, on a fresh read while no move can change its payer. On a cycle whose bill is issued it charges nothing and raises no reconciliation when every item's watermark already reaches that end; only something left is `ErrChargeReconciliation` |

```mermaid
flowchart LR
  classDef impl fill:#e6f4ea,stroke:#1e7e34,color:#0b3d1a

  cron["charge cron"]:::impl
  bj["billingjob<br/>per profile, per provider"]:::impl
  cache["cloud.Repo rows"]:::impl
  brp["billingresource registry"]:::impl
  plans["price plans and rules"]:::impl
  eng["pricing.Engine"]:::impl
  bill["current bill<br/>items and adjustments"]:::impl

  queue["PostgreSQL durable jobs<br/>fixed cutoff, bounded workers<br/>owner + epoch, DB-time CAS"]:::impl
  cron --> queue --> bj
  bj --> brp
  brp --> cache
  bj --> plans
  brp -->|"BillingResource"| eng
  plans --> eng
  eng -->|"rule results"| bill
```

Public IPs from the Proxmox pool and project templates are not billing units yet
(Planned); they are bounded by quota (`floatingIps`, `diskGb`) in the meantime.

---

## C4.5 Sandboxes: the usage path and the release gates

### Custom template build image handoff

**Why:** the controlled SDK COPY/RUN diagnostic finished Kaniko successfully but its separate push failed on the
final Docker-schema-2 manifest PUT (Zot 415 / `MANIFEST_INVALID`). `BuildObjects` now forces `--image-format=oci`
and writes `--oci-layout-path=/out/image`; the unchanged pinned crane pushes that directory and reports its digest
through `/dev/termination-log`. Both choices matter: a layout can contain Docker manifests, while crane's tar loader
reconstructs Docker schema 2. Exact pinned Kaniko was checked locally without network/credentials: the explicit
format yields OCI manifest, config and layer types, unlike layout-only output. SDK post-fix acceptance is a separate
rollout check, not implied by this local test.

**Readable output boundary:** the first actual OCI-directory rollout exposed a second issue: root-written OCI layer
blobs may be `0600`, while the pinned push container runs as UID 65532. A credential-free `prepare-output` init now
runs after Kaniko exits and before push, reusing the pinned debug image with only `/out` mounted. Its fixed script
validates the whole physical image tree first, rejecting symlinks, special files and multiply linked files, then makes
files `0444` and directories `0555`. Traversal/chmod errors fail closed. It runs UID/GID 0 with all capabilities
dropped, no privilege escalation and a read-only root filesystem; nonroot push mounts `/out` read-only. The helper
never sees base cache, config, registry CA or any credentials. Local exact-image checks cover untouched root-produced
blobs, identical before/after hashes, nonroot read failure/success, and adversarial rejection before mode changes.

`fetch -> base -> kaniko -> prepare-output -> push` is enforced by normal init sequencing. Project quotas/deadline and
gVisor are unchanged. User-code Kaniko still has no registry credentials and reads the pinned base cache read-only;
only base/push have their existing scoped credentials. No tool-image version, snapshot path or registry acceptance
policy changes. Build status and digest parsing remain unchanged. [Diagnosis and evidence boundary](../../managed-sandbox.md#77-sdk-custom-build-format-diagnosis-2026-11-09).

### Cold project-built template create readiness

**Why:** after both image-format/handoff fixes, the actual SDK build reached READY with all five build containers
exiting 0, but its first runtime image pull took 57.813 s, exceeding create's 50 s wait. This was a readiness-budget
failure, not another failed build or proof of no capacity. `resolveCustomTemplateWithKind` takes the ready image and
kind from the same owned record; only a normal build (`kind == ""`) enters the cold-create path. Built-ins, snapshots,
unknown future kinds, fork and resume retain their original 50 s behavior, including short-lifetime creates.

The cold path permits at most 120 s across readiness/cache work/final access read, bounded by the original request
context and the server-generated saved `shutdownTime` minus 5 s. The original expiry is captured before live data can
replace the cache payload. Checks after slow reads/cache/access prevent a late RUNNING response or shifted live end
from yielding 201. Missing/malformed expiry never grants the extended budget. Failure uses the same uncancelled
native cleanup (`cleanupFailedStartup`: up to three delete tries within 30 s); `sandboxEnd` deletes now and ends the row
without reading the sandbox again, so only a Ready the start itself stored is billed. No lifetime extension, quota
change or minute-minimum billing-policy change is introduced. SDK HTTP timeout
is separate: cold custom clients should explicitly allow 150 s, disable retries and request a useful lifecycle such
as 300 s; stock defaults do not guarantee the longer wait. [Compatibility limits](../../e2b-compat.md#behaviour-that-differs).

### Usage and release gates

| Symbol | Location | Role |
|---|---|---|
| `Handler.sandboxBillingGate` | `internal/platform/project/cloud_sandbox.go` | `refuseNewUsage` (deleting or DISABLED, so an operator's disable and a billing suspension alike), then the billing profile not SUSPENDED |
| `Handler.sandboxReleaseGate` | `cloud_sandbox.go` | The three release gates, cached per provider for a minute, fail closed |
| `Handler.wakeReleaseGate` | `cloud_sandbox.go` | The same for a function's wake only: an expired verdict that held is answered and checked again in the background (one check per provider, at most 30 s); no verdict, a refusal or a background check past its bound waits for a check of its own |
| `ExternalService.SandboxProjectQuota` | `internal/platform/externalservice/sandbox.go` | Per key: the project's value, else `config.sandbox.projectQuota`, else 5 sandboxes / 16 vCPU / 32768 MB / 0 GPU |
| `ProjectQuota.check` | `internal/cloud/sandbox/quota.go` | Live sandboxes plus the new one against the project quota (429); the provider's per-sandbox limits apply first |
| `Job.SandboxReleaseGates` | `internal/cloud/syncjob/sandboxgate.go` | NodeRestriction, isolation and fence, read through the Proxmox provider of the workers (`config.sandbox.proxmoxServiceId`) |
| `probeNodeRestriction` | `sandboxgate.go` | Two dry-run Node creates impersonating a node: plain must pass, with a `node-restriction.kubernetes.io/` label must be refused by NodeRestriction |
| `Service.CheckSandboxIsolation` | `internal/cloud/pve/network.go` | Datacenter firewall on and this portal's isolation DROPs exactly those `ReconcileIsolation` writes for `sandboxCidrs` |
| `Service.WriteProviderIsolation` | `internal/cloud/pve/network.go` | The provider-wide isolation set for a config, with no project and none of the provider-level sync's refusals, read back from the cluster firewall (`ErrIsolationNotInPlace`); nothing written when the set is in place; rules of other owners untouched |
| `acq.sandboxIsolation` | `internal/platformlife/sandbox_provider.go` | A platform run's own write of that set, under the SDN apply lock, right after it added the sandbox range to the provider (stage `cluster`) or took it away (off, Remove) |
| `Service.CheckSandboxFence` | `internal/cloud/pve/sandboxfw.go` | Read-only: the current generation's sets and group exist unchanged, every untainted Node is a pool VM whose firewall reads back in place and whose filter is pinned to its address; and `sandboxReach`: no enabled `FORWARD` rule of the cluster firewall, first match first, drops a flow of `clusterFlows` before an ACCEPT covers it (computed from the rule list by `forwardVerdict`, no probe) |
| `Handler.DeleteProjectSandboxes` | `cloud_sandbox.go` | D9: called by `billingCloudSuspender` on suspend; deletes every live sandbox and ends its row |
| `Handler.teardownSandboxes` | `cloud_sandbox.go` | Project deletion: delete, end and archive every sandbox row, then `DeleteProjectNamespace` |

Allowed while the project is DISABLED: list, `GET_LOGS`, delete. Refused: create, `EXEC`, `SET_TIMEOUT`
(the allow-list of `cloudAction` and the gate above), `REFRESH`.

```mermaid
flowchart TB
  classDef impl fill:#e6f4ea,stroke:#1e7e34,color:#0b3d1a

  req["create / EXEC / SET_TIMEOUT"]:::impl
  susp{"refuseNewUsage, profile SUSPENDED?"}
  r409["409 / 403"]:::impl
  gates{"release gates hold?<br/>(cached 1 min)"}
  r503["503 not available"]:::impl
  quota{"create: live usage + new > project quota?"}
  r429["429 quota exceeded"]:::impl
  ok["Sandbox CR / exec / patch"]:::impl
  nr["NodeRestriction<br/>dry-run Node as a node"]:::impl
  iso["isolation<br/>cluster firewall DROPs"]:::impl
  fen["fence<br/>VM firewall, pinned filter"]:::impl

  req --> susp
  susp -->|"yes"| r409
  susp -->|"no"| gates
  gates -->|"no"| r503
  gates -->|"yes"| quota
  quota -->|"yes"| r429
  quota -->|"no"| ok
  gates --- nr
  gates --- iso
  gates --- fen
```

## Sequence (a): create server

The caller-scoped `cloudIdempotency` row is claimed before dispatch. The server and disk import queues bind it
in the same transaction as the BUILD row and job. Other creates settle conditionally by attempt ID; an unknown
result holds the key even after the in-progress deadline. Each handler marks dispatch after validation;
only a proven first-write firewall refusal can undo that mark, never a response header. `cloudCreateLookup` reads the key and verifies
the project row without provider refresh. It returns identifiers and state only. The access log redacts the key.

```mermaid
sequenceDiagram
  autonumber
  participant SPA as web/client
  participant H as project handlers
  participant J as ServerJobRunner
  participant PS as pve.Service
  participant PVE as Proxmox API
  participant R as cloud.Repo
  participant SJ as syncjob
  participant BJ as billingjob

  SPA->>H: POST /project/{id}/cloud type SERVER, Idempotency-Key (one per submission, kept while the form is unchanged)
  alt the key's first request still runs
    H-->>SPA: 409, Retry-After (the console goes to Servers and says the server is still being created)
  else the key's create succeeded, same body
    H-->>SPA: the first answer's status and the server as it is now, Idempotency-Replayed: true
  end
  H->>H: flavor, template, project network required
  opt GPU flavor with a limit
    H->>R: gpuQuotaLock per project, held until the reservation is there; GPU quota over the rows and reservations of every location and the node groups at their maximum
  end
  H->>R: reservePVEServer: project quota lock, enforcePVEQuota over rows + reservations, insert reservation (503 if usage unreadable)
  H->>PVE: storage detection (storage + cluster resources), template config
  H->>H: profile refuses boot disks (capacity class or bootDisk false): 409
  H->>H: profile nodes = nodes where its storage is active (409 when none)
  H->>H: local template or local profile storage: pin to the template node (409 when the profile is not active there)
  H->>PVE: nodes, cluster resources (vm)
  H->>R: the provider's queued creates (pveServerBuild) whose VM is not listed yet: counted on their node
  opt GPU flavor, under the same place lock
    H->>R: GPUHolds: the mappings of servers being built
    H->>PVE: PCI mappings, then the configs of the VMs on nodes with cards
    H->>H: GPUCards.Sets: the closest free cards per node (409 when gpuSameSocket and none share a socket)
  end
  H->>H: PickNode (capacity, allowed nodes, a set of GPUs, profile storage free >= disk + headroom)
  H->>R: pvePlaced: node and GPU mappings on the reservation (503 when it is gone)
  H->>PS: ServerSecurityGroups (ensure default group)
  H->>R: one transaction: row in BUILD (externalId pc-build-…), job pve.server.create/v1, its record (pveServerBuild)
  H-->>SPA: 202 the row (the idempotency record keeps its id and the job's)
  J->>R: claim the job (lease renewed every third of it, each renewal bounded by a third; the build is cancelled 2/3 of a lease after the last renewal that held, or at a lost lease)
  opt a run that stopped, or lost its VM after the rename (VMLeftError.Named), left something
    J->>PVE: no uuid yet: is the clone's task still running (yes or node down: Defer 15 s), one that was cut off is named in the log (RemoveStoppedClone)
    J->>PS: RemoveBuild: its clone still under the build name is destroyed (locked or node down: Defer 15 s), address, seed and egress record freed
    J->>PS: ResumedServer: its vmid holds the VM of the recorded uuid under the server's name: started if needed and StillWanted passes, read back, no new clone (node down: Defer 15 s)
    Note over J,PS: Build missing before publication: VMGone must prove absence before releasing that row's net0 allocation. The full sync checks failed creates again past the build grace period.
  end
  J->>R: Checkpoint: the run's build name
  J->>PS: CreateServer
  loop until a clone is done, within the create's 15 minutes
    PS->>PVE: NextID, one create of the provider at a time (takeVMID)
    PS->>PVE: SourceOK: the image resolved again: same vmid and node, still a template (otherwise ERROR "Image … is no longer available")
    PS->>PVE: full clone (target node, profile storage) into project pool under the build name (refused for a taken vmid or a lock: again)
    PS->>J: CloneTask, Cloned: Checkpoint the vmid and the clone's task, no uuid yet
    PS->>PVE: wait for the clone's task (lost polls retried, another create has the vmid: again)
    Note over PS,PVE: again = NextID and the clone once more, after a jittered wait doubling to 15 s
    opt the task ended on a volume that is there already under the vmid (PassOver, ten times at most)
      PS->>PVE: is the vmid free, or its VM one of another name (asked for 30 s; not proven: the create ends as below)
      Note over PS,PVE: again at once: NextID passes that vmid over for an hour in this process, the volume stays, one WARN
    end
  end
  alt clone failed for another reason or its wait was lost
    PS->>PVE: stop the task, wait for it, destroy the VM only if it has this build name
    PS-->>J: error (VMLeftError while the task is not known to have stopped)
  end
  PS->>PVE: read config
  PS->>J: Cloned: Checkpoint the vmid with the VM's SMBIOS uuid
  Note over PS,PVE: from here a step that fails destroys the VM only if it still has this uuid, asked before its stop and again before the destroy (undoBuild), a lost lease leaves it to the next run
  PS->>PVE: set config: cores, memory, tags, net0 on vnet with firewall=1, drop extra NICs
  PS->>PVE: grow boot disk when it is smaller than asked
  PS->>PVE: add security group rules
  PS->>PVE: SecureVM: ipfilter-net0, firewall options
  alt grow or firewall step failed
    PS->>PVE: destroy VM
    PS-->>J: error: the row shows ERROR; the key stays uncertain unless no effect was possible; the job is dead
  end
  PS->>J: StillWanted: the project's gate read again (deleting, suspended, gone)
  alt refused
    PS->>PVE: destroy VM
    PS-->>J: the gate's error: J releases the address, seed and egress record made before the destroy (a younger one is another create's, which took the freed vmid), the row shows ERROR
  end
  PS->>PVE: set config: name (the build is whole)
  PS->>PVE: start VM (a failed start keeps the server, the reason in data.server.fault)
  PS-->>J: cache row
  J->>R: Checkpoint: the row moves to the vmid (ChangeExternalID) and takes the server's data, reservation and record deleted
  J->>R: Complete the job; audit CLOUD_RESOURCE_CREATE SUCCESS under the vmid (a failed build: FAILURE with the reason, the ERROR row written by id, key freed in the same transaction)
  SPA->>R: GET the row every 5 s while it reads BUILD
  SJ->>PVE: every 15 min, per project: RemoveStaleBuilds (build-named VMs older than 25 min are destroyed; rebuild donors older than 25 min and VMs of cut image imports older than 70 min too, they hold no address; one still locked is logged)
  SJ->>SJ: right after each destroy, PublicIPRepo.ReleaseServerBefore: the project's addresses of that vmid made before it (own 30 s context)
  SJ->>R: ForgetSweptBuildEgress: drop the project's pre-destroy policy only if it matches the removed build's UUID (own 30 s context)
  SJ->>PVE: pool VMs (a build-named VM, or one without the proxcloud tag and without a row, is no server)
  SJ->>R: Reconcile rows
  SJ->>R: a snapshot or protection that ended: its SERVER_ADDON history row, in the row's transaction
  BJ->>R: every minute, GetBillingResources, and the rows archived this month
  BJ->>BJ: instance and traffic units, rate, bill item
```

### Servers from customer disks

`queueFileServer` checks the location’s `server-import` switch, selects a node and commits a `BUILD` row, quota hold and `pve.server.import/v1` job together. Older copy workers do not claim this kind. The request supplies links or file lengths, never storage paths. Links are sealed for the project, provider and migration. The worker applies the image URL checks, including each redirect and dial. Uploads match the pending row and project. Both paths stream to generated import names under the provider upload lock and check virtual sizes before copying.

The same staging worker as below reserves an address before repair, removes temporary files, and hands a repaired guest to its project without an operator action. It promotes the pending row instead of adding a second server. A failed repair records the reason on that row without handing over or billing the VM.

### Operator disk copies

`project.RunMigrations` claims `pve.migration/v1`. The `pveMigration` record holds the revision, staging identity, source metadata and task receipts. `pve.Staging` checks the pool, VM and disks before each change. `migrationPending` counts the store's remaining bytes and recent copies under the pool and store lock. For UEFI, the first copy task creates the variables disk and records it with the guest disks. When the provider names a repair CD and its SHA-256, `migration_repair_pve.go` verifies it before staging and again before boot. If Proxmox does not report a digest, the API reads the ISO from the operator's read-only mount at `/var/lib/proxcloud/migration`. The optional Compose mount persists across install reruns and upgrades; Helm uses the API's extra volumes and mounts. It runs `inspect` and `repair` through the guest agent. The record holds the command intent, process ID and result. `pve.Staging` shuts down the isolated VM and verifies that the CD and its boot settings are gone.

At `ready` the copy waits outside the project pool. `GoLiveMigration` reserves a private address and CPU and memory quota. For a repaired guest, the address must be free and the subnet must match `repair.network`. The worker uses the same MAC and checks the network again before configuring the VM. It optionally starts the VM in staging. It checks each row’s type and VM UUID under the external ID lock and transfers quota to the server and disk rows in one checkpoint. That checkpoint also drops any outbound policy from the previous VM with that number. The sampler keeps pending rows without asking the staging node to prove the project inventory. The worker locks the project row for the pool change so a disable cannot pass it. After the move, the worker or the first project action verifies both pools and the VM UUID. It commits `live`, clears `pendingMigration` and stamps `handedOverAt` on the server and disks together. Live and archived meters start at that receipt. Rows without it keep their original billing dates.

If the move is refused, an operator can retry from `attention` with `handoverRefused`. `MigrationAction` queues `going-live` with the same `serverId`. As with a customer import, the worker retries only `MoveToProject`, never the copy or start. A pool, identity or configuration conflict blocks retry.

`pve.Unanswered` separates a request without an answer from a refusal. `runMigration` then defers the job and never ends it. Only an operator's `going-live` before the start request returns to `ready` instead, and `SettleConfigure` ends its configure task before a later removal. `writeMigration` shows a failed or cancelled customer import as `ERROR` on its row as soon as the cleanup begins, because that cleanup can wait for the node without a limit. `Staging.submitted` records `not-sent` when a request provably did not leave. For a lost answer, `settleLost` waits `lostReplyGrace`, then decides from the active tasks, the VM and the store. It never removes anything. A number that another guest has by now (`numberTaken`) proves that the staged VM is gone. `settleCopies` runs hourly in `expireMigrations`, apart from the job queues, and observes the copies in `attention` without a result, because `migrationPending` keeps other copies off their storage.

## Sequence (b): create network

```mermaid
sequenceDiagram
  autonumber
  participant SPA as web/client
  participant H as pveCreateNetwork
  participant L as sdn-apply lock
  participant PS as pve.Service
  participant PVE as Proxmox API
  participant R as cloud.Repo

  SPA->>H: POST cloud type NETWORK, name, cidr optional
  H->>H: enforcePVEQuota networks 1
  H->>L: lock (409 if busy)
  H->>PS: BeforeApply: node legs, unapplied node and SDN edits (409 paused, nothing staged)
  H->>PS: SubnetCIDRs
  PS->>PVE: list vnets and subnets, all projects
  H->>H: pvePickCIDR inside cidrPool, no overlap
  alt isolation evpn-per-project
    H->>PS: EnsureProjectZone ZoneIDFor(projectId)
  else shared
    H->>PS: EnsureZone default zone
  end
  H->>PS: CreateNetwork: stage vnet and subnet
  H->>PS: ReconcileIsolation (cluster firewall rules)
  PS->>PVE: reconcile cluster firewall rules
  opt reconcile failed
    H->>PS: unstage vnet
    H->>L: unlock
    H-->>SPA: 502, stop
  end
  H->>PS: ApplyAndWait
  PS->>PVE: PUT /cluster/sdn, wait task
  opt apply failed
    H->>PS: unstage vnet, reconcile, apply again
    H->>L: unlock
    H-->>SPA: 502, stop
  end
  H->>L: unlock
  H->>R: insert NETWORK row, audit
  H-->>SPA: 200 resource
```

## Sequence (c): project teardown

Triggered either by the operator's delete-project-now action (the `Teardown`
callback wired in `cmd/api/main.go`, run in the background) or by the scheduled
deletion job (`internal/platform/project/deletion.go`, through the
`projectTeardownDeleter` adapter in `cmd/api/main.go`). Both run `TeardownProject`
(`internal/platform/project/teardown.go:76`). Every Proxmox leg is idempotent, so a
failed teardown reports incomplete and can be re-run.

While a function still holds a custom domain, `TeardownProject` keeps the project in `DELETE_IN_PROGRESS`
and defers DNS zones, certificate places and orders, and DNS credentials. Other resources can be removed
without waiting for the claim to expire. The deletion job treats this as a normal wait, not a failure.

Before removing a Proxmox location's networks, `pveTeardownNetworks` calls `endProjectPeerings`
under the same SDN lock. It marks the rows removing, writes the local end marker and removes and
checks the applicable rule, including a rule owned by the other project. An unconfirmed local
withdrawal holds teardown at this step. A remote outage does not hold local range release once the
local rule is gone; the peering sweep settles the other side later. Pending requests don't grant
traffic and are removed with the project's remaining rows.

On an opted-in DBaaS provider `CreateRegisteredDatabase` reserves the original row under the external-ID
lock. `kamajik8s.CreateDatabaseObject` sends one collection POST per marker and Application. Only the two
matching 201 replies can bind their UIDs to that operation. Inventory carries a transient UID and target,
never a registration; unconfirmed or changed generations cannot refresh the original row.

For registered databases the locked row holds `DELETING` and the original billing inputs. The API and
row-driven maintenance sweep install a short-lived operation finalizer, request zero-grace deletion by UID
and revision, then persist the matching Application's deletion timestamp before removing that finalizer.
`DatabaseClusterProvider` uses this cutoff for both live and archived rows; unconfirmed intent holds the meter.
`PendingDatabaseDeletes` scans by provider and original row, even without a marker. `finishRegisteredDelete`
requires engine, Services, pod, PVC and PV checks plus credential cleanup and backup disposition. It commits
`databaseRelease` on the live row. A later sweep rechecks inventory and removes only the recorded marker
revision. After direct absence, `ArchiveDatabaseRelease` locks the external ID and row, copies the committed
evidence and billing snapshot to history, then deletes the live row in the same transaction. The default
DBaaS role does not grant the extra PVC/PV inventory permissions; see the operator guide before opt-in.

For a managed database, both project teardown and single-row DELETE call `dbaas.Service.DeleteDatabaseRow`.
While the Application exists, `cloud.Repo.BindDatabaseCleanup` locks the original row and commits the operation,
project, provider, database, engine, namespaces and observed Application and marker UIDs before the conditional
marker patch and Application delete. Archive copies this private binding to `cloudResourceHistory`, outside `data`.
Both orphan sweeps re-read the marker and check Kubernetes Services. `RecordDatabaseServiceCheck` locks the
matching registered row or legacy archive and commits the first observation before reaping a bound marker. Failed writes retain the
marker. The sweep checks the marker, Application and Services again after commit, then confirms marker
absence by a direct read after deletion. Legacy unbound markers still use the prior cleanup path. The observation
does not establish provider acceptance time, creation identity, storage release or address reclamation.

```mermaid
sequenceDiagram
  autonumber
  participant OP as Operator
  participant T as TeardownProject
  participant PS as pve.Service
  participant PVE as Proxmox API
  participant L as sdn-apply lock
  participant IP as PublicIPRepo
  participant R as cloud.Repo

  OP->>T: deletion job sweep (flagged by delete now, or past its grace window)
  T->>T: sandboxes first (delete, end and archive the rows, drop sb-<project>), then managed K8s and DBaaS rows
  T->>PS: TeardownProjectPool
  PS->>PVE: stop and destroy every VM in the pool, delete pool
  T->>L: lock
  T->>T: endProjectPeerings marks live rows REMOVING
  T->>PS: Write local end markers, remove local peering ACCEPTs and confirm withdrawal
  Note over T,PS: Retry without releasing ranges if local withdrawal is unconfirmed
  T->>PS: TeardownProjectNetworks
  PS->>PVE: remove subnets, vnets (staged), project isolation rule
  T->>PS: DeleteProjectZoneIfEmpty (staged)
  opt anything staged
    T->>PS: ApplyAndWait
  end
  T->>PS: DeleteProjectSecurityGroups
  T->>L: unlock
  T->>IP: ReleaseProject
  T->>R: archive the project's rows
  T->>T: remove the project's invitations, cancel their queued mail
  T->>T: mark project DELETED (or stay DELETE_IN_PROGRESS for the next sweep)
```

## Sequence (d): per-org SSO login

The guard runs in `pkg/auth.Enforce` before any handler, so a refused identity never gets a
ProxCloud user, whichever route it calls first. Keycloak runs before ProxCloud sees anything, so
an IdP asserting a foreign address does get a Keycloak account; `SweepForeignUsers` removes those,
and the removal of the provider takes the last ones along (`Service.removeBroker`).

A guest of the organization's Microsoft Entra tenant goes the same way with two differences. The SPA finds the alias from the
organization invitation or from the sign-in address `/sso/<alias>` (`DiscoverGuest`), never from an e-mail address. And where the
guard would refuse the address, `guest` checks the `entra_*` claims, at the first sight with fresh reads of the provider, the
verified domains and, with `invited`, the invitation; `POST /user` then stores the mark (`user.User.Guest`) with the binding. The guest
becomes a member by accepting the invitation, or just in time with `all` and `autoProvision`.

A session through a provider the operator added to the realm for everybody is not in the diagram:
there is no discovery step and no organization. The SPA's sign-in page (`Login.tsx`) shows a button
for each provider of the public `GET /api/v1/auth/providers` and sends `kc_idp_hint` with the alias
of that answer, never one from the URL. The page that asked for the sign-in travels in the OIDC
state and is restored by the router only as a path of the console (`lib/signin.ts`). The guard asks the realm about the alias
(`realmProvider`, Keycloak Admin API, one answer a minute), judges the session like a password one
(enforce-SSO, and never an account bound to an organization's IdP), and `POST /user` creates the
user with no binding and no membership.

```mermaid
sequenceDiagram
  autonumber
  participant U as User
  participant SPA as web/client
  participant API as proxcloud-api
  participant KC as Keycloak customer realm
  participant IDP as Tenant IdP

  U->>SPA: enter email
  SPA->>API: POST /api/v1/auth/sso/discover
  API-->>SPA: alias of the IdP for a verified domain, nothing else
  SPA->>KC: authorize with kc_idp_hint, login_hint
  KC->>IDP: OIDC or SAML brokering
  IDP-->>KC: assertion with email and groups
  KC->>KC: proxcloud first login (stock flow until the realm has it), no silent account linking
  KC-->>SPA: tokens with idp, idp_groups, email_verified, scope proxcloud-sso, and entra_* for an Entra provider with guest access
  SPA->>API: POST /user
  API->>API: guard: IdP active, verified email in its org's domains (or a guest of its Entra tenant, see above), account not bound elsewhere
  alt refused
    API-->>SPA: 403 sso_* and no user row
    SPA-->>U: explains why, offers sign out
  else accepted
    API->>API: bind user to the IdP, JIT membership, role from group mapping, never admin
    API-->>SPA: user
    SPA->>API: later requests
    API->>API: guard again, plus enforce-SSO and break-glass
  end
```
