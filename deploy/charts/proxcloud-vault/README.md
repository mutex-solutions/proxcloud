# Managed Vault: private chart and three-voter preview

This is a disabled installation component, not a supported customer deployment.
The platform BOM does not select it. A normal render is empty. The enabled
example uses reserved addresses for **render tests only**. It requires
Kubernetes with StatefulSet claim retention, Cilium, MetalLB, `cluster.local`
DNS, a `system` node and a compatible RWO storage class. One voter tolerates
no failures. Restarting it interrupts service. The [Managed Vault operator guide](../../../docs/managed-vault.md)
explains preparation, site readiness, publication and recovery. Rendering this chart does not enroll a site or a workload edge.

```sh
python3 -m unittest discover -s tests -v
helm template vault . -n vault -f examples/values-enabled.yaml
helm template vault . -n vault -f examples/values-enabled.yaml -f examples/values-three-voters.yaml
```

The tests need Helm and PyYAML. With Linux, OpenSSL and `haproxy` on PATH
(or `HAPROXY` pointing to it) they also parse the generated configuration
with an ephemeral in-memory test certificate. This is not a runtime test.

## Installation contract

Use only the dedicated `vault` namespace. For the default one-voter profile and installation `pi-1234abcd`,
let `N` be `bao-pi-1234abcd`. Before scheduling, the installation controller
must verify ownership and supply these existing Secrets out of band:

| Secret | Required entries |
| --- | --- |
| `N-tls` | `tls.crt`, `tls.key` for `N-0.N.vault.svc`, signed by the server CA. |
| `N-edge-tls` | `tls.crt`, `tls.key` for `privateHost`; `client-ca.crt` dedicated to the portal's private client; `server-ca.crt` for the voter. |
| `N-seal-<sealID>` | Immutable Opaque Secret with one entry, `current.key`: exactly 32 binary bytes bound to one permanent [static seal](https://openbao.org/docs/configuration/seal/static/) generation. |
| `N-bootstrap` | Only on first initialization: `initialize.json` with the installation's one-use [initialization](https://openbao.org/docs/configuration/self-init/) steps. Never create a second audit device at `to-stdout`. |

The portal makes this material once per onboarding operation and keeps it
sealed (`internal/platformlife/vault_bootstrap.go`): one authority for the
voter and the private edge, another one only for the portal's client
certificate, and five AppRoles in `initialize.json`. Certificates last two
years; the kept authorities (ten years) sign the next ones, so the CA files
do not change on renewal. The five root policies cannot be changed after the
first start, because no login may write them. The same file makes the control
data of the installation: one KV version in `pc-vault-control-kv` and one
Transit key in `pc-vault-control-transit`, no customer data. The portal checks
them before each snapshot and after a restore. The fifth AppRole,
`pc-vault-recovery`, can only replace the SecretIDs of the provisioner, the
evidence and the snapshot login on a restored voter.

The private edge accepts only portal IPv4 `/32` sources, the recorded SNI
and Host on port 9445, a verified client certificate and the method/path
shapes implemented by `internal/cloud/vault`. The exact `GET /v1/sys/health`
check uses mTLS only, rejects a Vault token and has no namespace selector.
It checks active status, the version and the recorded cluster ID, not custody
or backup readiness. The edge logs route labels, not
URLs. The root-scoped Raft route accepts a snapshot GET and ordinary restore
POST, never forced restore. A snapshot reader must not have restore permission.
Two more exact root-scoped GETs, `raft/configuration` and
`raft/autopilot/state`, show the voters and how far each one has caught up. A
root-scoped POST to `sys/step-down` lets the portal move the active role before
it restarts that voter; only the evidence login may use it.
Every other `sys/storage` path answers 404.
This private edge never serves a public client. With `ui.enabled` it also
answers a GET for the static files of the [browser console](#browser-console),
without a token or query.
The server's [declarative file audit device](https://openbao.org/docs/configuration/audit/)
writes to stdout, with retention controlled by the site's kubelet and log
collection. Restrict namespace and log access to trusted platform operators.

`bootstrap` defaults to false. An empty disk without the one-use file stays
uninitialized and unready. Only for a claim it has just created may the
controller request the bootstrap mount. After verifying the disk, identity and setup,
remove bootstrap privileges and the Secret, render without it, and explicitly
replace ordinal zero (`OnDelete`). Confirm the original cluster ID on restart.
Never bootstrap a replacement for a missing disk. Retain the claim, server and
its network fence until an approved data-removal flow confirms ownership.
Coordinate TLS renewals with an edge rollout and a controlled voter restart.

Give the fixed `pc-vault-provisioner` role `list`, `read`, `update` and
`delete` on `secret/metadata/*`, and `list` and `read` in **one** rule for
`transit/keys/+`, scoped to the managed project namespaces. (OpenBao denies the
list when a second rule names `transit/keys` alone.) The bootstrap file that the
portal generates contains these rules and lets the provisioner manage and issue
the fixed `pc-kv-admin` role. For an existing installation, update the
provisioner policy in OpenBao to match before anyone destroys a version or
forgets a path. The portal uses these permissions to stamp a new KV path
with its opaque item ID and recover pending quota entries from metadata. Do
not grant metadata updates or deletes to console or workload roles. Recovery never
resubmits the secret write or key rotation. Keep portal and OpenBao clocks
synchronized: recovery leaves an unstamped item pending if OpenBao reports it
was created more than five minutes before the reservation. Inspect the
`vault: inventory repair incomplete` warning for identity mismatches without
logging the underlying paths, keys, or secret values.

Use the private edge from chart 0.5.0 or newer for Transit key configuration
and deletion. On the first such admin request, the portal installs and checks
`pc-transit-manage` in the project namespace. The existing provisioner can
issue that child role but cannot change or delete a key itself. If deletion
is interrupted, recovery can disable deletion and verify the key, or confirm
its absence. It never repeats the delete. Keep encryption upserts disabled.

Removing a project's Vault needs `delete` on `sys/namespaces/+` for the
provisioner and an edge that lets it through; the bootstrap file and this chart
have both. OpenBao refuses a namespace that has child namespaces.

`dataSlot` selects the retained disk. Slot 0 uses the claim `raft-N-0`, slot
2 uses `raft-r2-N-0` (with three voters, `raft-N-ha-r2-<set>-<i>`). It exists
so that a restore gets a new disk and the old one stays as it was. Only the
installation's restore may raise it, after the old StatefulSet is gone: claim
templates cannot be changed in place. OpenBao writes a snapshot to a
temporary file before it restores it. `TMPDIR` puts that file on the Raft
disk, so a restore target needs free space for one more copy of the snapshot.

## Separate workload edge (off by default)

`native.enabled` adds a **different** Deployment, Cilium policy and
LoadBalancer on `native.publicAddress:443`. Select it only after bootstrap;
the three-voter render also requires `haStage: complete`. Point workload DNS
for `privateHost` (the public certificate's name) at that distinct, unused
workload MetalLB VIP. The private edge keeps its own address and source fence.
The public edge connects **only** to `native.portalAddress:9446`, verifying
`native.portalHost`. For a Kubernetes portal, see the [private listener
configuration](../proxcloud/README.md#optional-private-listener-for-enrolled-vault-edges).
Allow another 128 MiB and 100m CPU on a system node. There is no DNS egress or
private listener fallback.

From chart `0.5.2`, one source IPv4 address can hold 64 of the workload edge's 256 concurrent
connections. Connections above that limit are refused before TLS. The Service keeps the source
address (`externalTrafficPolicy: Local`); clients behind one NAT share the same allowance.

`native.tlsSecret` names an immutable Secret in `vault` that holds `public.pem`
(the public certificate, chain and key), `edge-client.pem` (the dedicated
mTLS leaf and key), and `portal-ca.crt`. The edge leaf has one URI SAN:
`spiffe://proxcloud/vault-edge/<installationID>`. Keep these keys out of all
values and status. Use a separate name; private edge, voter, seal and
bootstrap Secret names are reserved for both topologies. The immutable
ConfigMap is named from its content; the Deployment mounts the new name
when the config changes.

#### Sign in with OIDC

`native.signInOrigin` is `https://host[:port]` of the customer issuer. The portal
sets it when an operator [connects the sign-in client](../../../docs/managed-vault-public-tls.md#connect-the-portal);
never set it by hand. It adds one egress rule to the voters: TCP to that host and
port. Cilium learns the addresses from the DNS answers, so its DNS proxy must be
on (the default). An issuer in the same cluster is not reached this way.

The private edge lets the portal enable `auth/oidc` in a project namespace, write
its configuration and the roles `reader` and `writer`, and pass on the start and
the callback of a sign-in. It logs route names only, never a query. The
provisioner needs these rights. The generated bootstrap file has them, and no
login can add them to a running Vault:

```hcl
path "+/sys/auth/oidc" { capabilities = ["create", "update", "sudo"] }
path "+/auth/oidc/config" { capabilities = ["create", "read", "update"] }
path "+/auth/oidc/role/+" { capabilities = ["create", "read", "update", "delete"] }
```

#### Enroll or renew the native edge

1. Prepare Vault with `vault.native` set. Use a release with a pinned Vault
   chart and a recorded, post-bootstrap workload, and wait until the
   installation is ready. Runs leave the edge out until the first enrollment
   has created its TLS Secret. **Do not create that bundle by hand.**
2. In the workload cluster's `vault` namespace, upload the public certificate
   and matching key as `tls.crt` and `tls.key` in `publicCertificateSecret`,
   or configure cert-manager to issue into that Secret. The portal can do
   either for `N-public-tls` (below). The leaf must cover `vault.host`. Do not
   reuse the private Vault edge identity.
3. In the **seed** cluster's `pc-platform` namespace, provision
   `edgeClientTrustSecret` with the dedicated signing CA pair
   `edge-client-ca.crt` and `edge-client-ca.key`, and `portal-ca.crt` for the
   separate portal server CA ([commands](../../../docs/managed-vault.md#make-the-edge-identity)).
   Restrict access to the signing key. Give the
   [portal listener](../proxcloud/README.md#optional-private-listener-for-enrolled-vault-edges)
   only the client CA certificate, not its key. The portal issues a client
   leaf valid for up to two years, no later than the signing CA's expiry.
4. Call [enroll-native](../../../docs/api.md#managed-vault-edge-enrollment)
   using the configured `tlsSecret` name. A `202` means refresh the installation
   revision and repeat with the **same** name after Argo CD reports Synced
   and Healthy. Only `204` confirms the live edge. A lost create response
   does not authorize using a Secret found by name; choose a fresh name if
   there is no recorded creation UID.

Before either leaf expires, or after a chart upgrade, update the source
Secrets as needed and repeat step 4 with a **new** bundle name. The portal
changes only the Application's native edge values. It never deletes or
replaces a Secret. Native requests and new AppRole grants pause while the
replacement is pending. After confirmation only the new client pin is
accepted. A cert-manager renewal of the source alone does not rotate the
immutable mount.

For [managed public TLS](../../../docs/managed-vault-public-tls.md), the portal stages
an uploaded keypair in `N-public-tls` or writes the DNS-01 token to
`N-acme-cloudflare` (`api-token`). Only the latter sets `acmeEmail` in the
chart. Use the portal to prepare DNS-01 first: it reserves the issuer,
certificate and key names at admission for the managed Argo and cert-manager
service accounts in the original namespace. After bootstrap the chart creates
`Issuer/N-acme` and `Certificate/N-public` for `privateHost`, with
`N-public-tls` as the target. Name `N-public-tls` in `publicCertificateSecret`
and enrollment copies it into the immutable bundle. Renewing the source changes
neither an existing bundle nor the private API certificate.

The portal listener uses `PROXCLOUD_VAULT_NATIVE_ADDR` and file paths
`PROXCLOUD_VAULT_NATIVE_TLS_CERT`, `PROXCLOUD_VAULT_NATIVE_TLS_KEY` and
`PROXCLOUD_VAULT_NATIVE_CLIENT_CA_FILE`. Use a dedicated edge client CA,
restrict network access to edge sources, and restart for TLS file changes.
Do not expose this port as the general portal API. It has no
admin, MCP, token-renewal, or generic proxy routes. Workloads send an AppRole
login or the token of an enrolled Kubernetes service account, and read KV
data using the bound `X-Vault-Namespace` and original short-lived token. The edge and the portal keep the same closed
[list of requests](../../../docs/api.md#managed-vault-workload-endpoint),
which also has the lookups that the OpenBao Agent and command line make.
Switching the chart or listener on does not activate the
service: verified installation receipts, project adapters and live recovery
and grant checks are required. Only the four stateless Argo CD objects can be
recorded from verified reads during enrollment, never a Secret or Raft disk.

### Browser console

`ui.enabled` (default `false`) serves the console that OpenBao has built in.
It sets `ui` in `server.json` and opens the GET-only path `/ui/` on both edges.
The portal gets the files from the private edge without a token. Before a
sign-in the console also gets a fixed answer to its health, seal and sign-in
method requests. Data requests are the same closed list as for the command
line, with the same checks. Disabled, `/ui/` answers `404`.

Do not set the value by hand: `enroll-native` with `"ui": true` sets it and
verifies the edge ([steps](../../../docs/managed-vault-public-tls.md#the-browser-console)).
OpenBao reads it only at its start, so the voters need a restart afterwards.

## Three-voter render contract (W2, not released)

Chart source keeps `enabled: false`; enabling the example alone
still selects one voter. `replicas: 3` selects a **fresh topology**, not a
scale operation. It requires an explicit `haStage`. Kubernetes 1.31 or newer
supports the StatefulSet start ordinals used here. The portal makes the claims
and certificates of all three members and runs the three stages
([Three voters](../../../docs/managed-vault-raft-claim.md#three-voters)). Do not
change `haStage` by hand.

| Stage | What renders | What must be verified before advancing |
| --- | --- | --- |
| `seed` | Ordinal 0 only. This is the only HA stage allowed to mount the one-use bootstrap file. | Prove the installation, namespace, new volume and seal identity before initializing. Record cluster ID; verify audit and custody. Remove bootstrap privileges, unmount the file, replace the seed under `OnDelete`, and verify the same cluster ID. |
| `join-one` | Add ordinal 1 with its own retained RWO claim, member cert and TLS-verified `retry_join`; no initialization file. | Before rendering: the claim is bound to its own disk, on a host without a voter. After: record claim UID, PV UID and CSI handle per ordinal. Check unseal, cluster ID, actual voter membership and catch-up. Two voters need both: this is a transition, not a supported two-voter topology. |
| `complete` | Add ordinal 2 on the same terms. Two private edges select the active via verified TLS and exact HTTP 200 health (never `standbyok`). | Require exactly three healthy voters, verified backup and a tested restore. A ready pod, a healthy active or a rendered PDB proves none of these. |

For `N = bao-<installationID>`, the headless service is `N-ha`. Member
StatefulSets are `N`, `N-peer-1` and `N-peer-2`; each runs **one** pod,
starting at ordinal `i`. The pod's stable DNS name is `<set>-i.N-ha.vault.svc`.
Provision each `<set>-ha-tls` with its own `tls.key`, `tls.crt` including
that exact DNS SAN and `ca.crt` for the installation's peer CA. All voters
mount `N-ha-seal-<sealID>`; only the seed may mount `N-ha-bootstrap`.
`N-ha-edge-tls` has the same entries and portal-only trust as the one-voter
edge Secret. The `9445` source fence and route allowlist do not widen. Peers
alone gain access to `8200/8201` within this installation; no issuer, store
or public listener is added.

Voters require distinct Kubernetes nodes on distinct Proxmox hosts, which the
node label `topology.kubernetes.io/zone` names; so do the two edges. A system machine can host one of each: allow at least 1,280 MiB and
600m CPU for their requests **in addition** to existing workloads. Reserve
three separate Raft claims (`3 × sizeGiB`). Go preview validation requires
three system VMs at the autoscaler floor on at least three configured PVE
hosts. Desired placements and anti-affinity are **not** evidence of
actual host or storage independence. Verify both plus free space before any
availability claim. The voter PDB (`minAvailable: 2`) constrains voluntary
evictions, not crashes, node loss or direct Pod deletion. It renders only at
`complete`: with fewer voters it would refuse every drain. The portal restarts a
voter by an eviction, so this budget counts it together with a drain. The pod
template has a checksum of `server.json`: the server reads that file only at its
start, so a change of it needs new pods.

**Do not upgrade an existing one-voter release to three, reverse stages,
force-replace a StatefulSet or adopt a retained PVC.** The seed has the same
StatefulSet name but a different immutable selector, governing service and
claim template; the HA claims, config, Secrets, policies and services do not
reuse the single-voter ones. Direct Helm upgrades to an HA profile are
refused; a live upgrade also checks the existing seed's governing service
before accepting the single-voter profile. Offline Argo rendering cannot
perform this read; neither path proves disk freshness. The portal refuses to turn
a recorded one-voter workload into three. It gives no login, provider or backup
to a three-member workload before all three disks are recorded. A missing disk, key or identity means
stop; don't bootstrap a replacement.

**Release gates still open:** prove the three-member S1 resource marks,
join/failover under load and no customer path around the portal. Rehearse
the standby-first `OnDelete` restart that the portal does (one caught-up voter at
a time; active last) with two server versions; there is no failback to an older binary. Rehearse isolated restore with the matching
seal: fence old voters, restore one target from a verified snapshot, rebuild
empty peers sequentially, and verify voter/namespace identity, revocation
fence and audit before reopening. These are required drills, not tested
procedures. No HA, availability, recovery time or production support is claimed.

The unmodified server runs as a separate process from the image
`docker.io/openbao/openbao-distroless@sha256:65b3fe3e99e74da3238188eaa55699508d981197ac9906d3c7910a257a6512ee` (registry tag `2.7.4`):
upstream's own build of the same version without a shell or BusyBox, so `kubectl exec` offers only `bao` in it.
[OpenBao 2.7.4 source and
notices](https://github.com/openbao/openbao/tree/v2.7.4), [MPL-2.0](https://github.com/openbao/openbao/blob/v2.7.4/LICENSE).
The edge uses the same HAProxy digest as `proxcloud-services-gateway`.
