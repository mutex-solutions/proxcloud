# Managed Databases (DBaaS) — operator guide

ProxCloud runs customer databases as **ArgoCD Applications on a dedicated, ops-built DB
Kubernetes cluster** — the managed-Kubernetes (kamaji) delivery pattern pointed at a different
cluster. One database = one Application rendering the `database-cluster` chart
(`deploy/charts/database-cluster`), which emits the engine operator CR, a LoadBalancer Service
and a NetworkPolicy. ProxCloud stays stateless about desired spec: the Application's
`helm.valuesObject` is the state store, status is read back off Application health + the LB
Service.

## Database lifecycle registration

**Opt-in, new databases only.** Leave `config.database.lifecycle` absent during a rolling upgrade. Enable only
after all API, sync, maintenance, teardown and billing processes run the compatible release. Do not run older
writers or roll back to them while registered rows or outstanding cleanup operations exist. Removing the pin
is not a rollback: registered rows cannot be refreshed or deleted through legacy identity checks.

On a dedicated provider, set `config.database.lifecycle` to an object with three non-empty strings:
`target` (the operator's unique logical cluster ID), `epoch` (a unique registration generation), and
`argoNamespaceUid` (the verified UID of the configured Argo CD Namespace). Use verified HTTPS at a direct
Kubernetes API origin. Do not reuse the registration for a replacement or restored cluster, even at the same
address or with a copied Namespace UID. Freeze writes before retargeting and reconcile existing rows first.
The operator attests to continuity; the portal cannot detect a cloned cluster with identical metadata.

Before opting in, verify the provider can **list PVCs in each project namespace and list PVs cluster-wide**,
in addition to the normal DBaaS rights. These extra read permissions are intentionally not granted by the
default role. They expose cluster storage metadata; only enable this option on a dedicated cluster where
that access is approved. The portal checks inventory before a registered create. Use the standard chart
and operators whose pod and claim names contain the complete generated database ID as a hyphen-delimited
component. A retained PV with a matching claim reference holds the row until the operator resolves it.

The portal reserves the row, then requires matching creation responses for both the marker and Application.
`CREATE_UNCONFIRMED` means the operator must check the original operation, provider and both Kubernetes
objects. Preserve them; do not repeat a create or rebind by name. No automatic adoption or unconfirmed-row
removal is provided. No API-level increase is implied by this option.

Registered deletes add `proxcloud.io/database-delete-acceptance` to the Application's finalizers before a
UID- and revision-conditioned zero-grace delete. Do not remove this finalizer manually: it preserves the
original acceptance timestamp through a portal crash. The periodic database maintenance job resumes the
operation from the original row, not the queue. A broken registration, rejected patch or missing evidence
leaves `DELETING` for investigation; restore access to the original target and let the sweep retry.

After the Application disappears the sweep checks the engine object, tenant-facing Services, pods, PVCs
and PV claim references, and handles credentials and retained backup expiry. It saves the Kubernetes
release receipt before conditionally removing the marker. A later sweep rechecks inventory and confirms
marker absence before archiving. Loss of the marker **before** the receipt requires intervention. A
receipt does not certify physical media erasure, CSI backend destruction or MetalLB allocator state.

## Networking on Proxmox

No tenant network is involved. The chart's `<id>-lb` LoadBalancer Service gets its address from
**MetalLB**, out of the provider's `config.database.lbAddressPool` (annotation
`metallb.universe.tf/address-pool` on every tenant-facing LB Service: `<id>-lb`, the PostgreSQL
`<id>-ro-lb`, the OpenSearch `<id>-dash-lb`, and the Strimzi bootstrap + per-broker Services of
Kafka). The pool is a routable services subnet that tenants reach over their normal egress.
Leave the pool empty and MetalLB picks from any auto-assign pool.

When a customer restricts **Allowed CIDRs**, the load balancer allows those networks **and** the location's
[Platform addresses](configuration.md#cloud-providers) for maintenance. For example, with `192.0.2.10/32` for the
application and `192.0.2.20/32` for the portal, both can reach the port. Both still need credentials. The same filter
covers read endpoints, OpenSearch Dashboards and Kafka listeners. An empty customer list stays open to all sources.
Nothing else has to be listed: the database operators, exporters and backups use the addresses inside
the database cluster, which have no source ranges. Only the portal itself connects to the load balancer, from the Platform addresses.

The Application stores the customer list in `network.clientAllowedCidrs` and the effective list in `network.allowedCidrs`,
which the chart uses for `loadBalancerSourceRanges`. Without the first key, all existing entries belong to the customer.
Create, restore into a new database and **SET_ALLOWED_CIDRS** use the destination location's current addresses. The regular
services sync updates only the address lists, including for databases that keep running in disabled projects. For Kafka,
the operator applies the filter from the external listener to the bootstrap and broker Services. For other engines,
the chart sets the filter directly on the Services. If an earlier change is still in progress, the sync tries again later.
Removal and switch-off take effect at the next eligible sync; an address the customer also allowed stays allowed.
Do not run older API writers alongside this release: they read the combined list as the customer's.

**What `allowedCidrs` can and cannot isolate.** The filter sees the source address a connection
arrives with at the load balancer, which is the tenant's own address only when nothing translates
it on the way:

| Tenant network | Address the load balancer sees | What `allowedCidrs` can hold |
|---|---|---|
| SNAT on, `simple` zone | the Proxmox node's own address, the one of the node the VM runs on (measured) | only node addresses. The tenant subnet never matches: with it alone every connection is dropped |
| SNAT on, EVPN zone (the default zone kind) | the address of the zone's exit node, whatever node the VM runs on (not measured; it follows from where EVPN does its SNAT) | only exit node addresses. The tenant subnet never matches |
| SNAT off, or a VLAN zone, and the site routes the tenant subnet to the pool without NAT | the VM's address | the tenant's subnet, or single addresses of it |
| a site router that itself NATs tenants | that router's address | only that address, shared by every tenant behind it |
| any kind, SNAT on or off, and the node translates tenant traffic on the [platform bridge](managed-services.md#the-path-from-tenants-to-the-platform) (a node leg, or the one SNAT rule) | the platform-bridge address of the node that the traffic passes (not measured with SNAT off) | only these addresses (a `/32` each), for example `192.0.2.2/32`, shared by every tenant. The tenant subnet never matches. Ask the operator for each address your traffic can use |

With SNAT, allowing a node's address is not isolation: **every tenant behind the same NAT address
arrives with it and passes the filter**. In a `simple` zone that is every tenant whose VM runs on
the same node, and a VM that moves to another node is cut off. In an EVPN zone it is every tenant
that leaves through the same exit node, wherever its VM runs, so with one exit node it is every
tenant, and moving a VM changes nothing. No page or API tells a tenant these addresses. What then
separates tenants is the database's password and TLS only. (Measured on a lab, in a `simple` zone
only: the tenant subnet was refused and the node's `/32` let the VM in. That a second tenant
behind the same address passes follows from the SNAT rule and was not measured; nothing was
measured in an EVPN zone.) The same holds for NAS exports
([managed-k8s.md](managed-k8s.md)).

What a site must do, one of:

- **Route, do not NAT.** Give tenant subnets a route to the load balancer pool without source
  NAT (SNAT off on the networks that use databases, or a VLAN zone, and on the services side a
  route back to the tenant ranges), and tell tenants to put their own subnet in `allowedCidrs`.
  Switching SNAT off on an existing network needs the [clean-up script](cloud-integration.md#leftover-snat-rules) on the
  Proxmox nodes: without it the load balancer goes on seeing the node's address.
  With SNAT off in an EVPN or `simple` zone the Proxmox nodes still route the traffic, so the
  provider's isolation rules still keep tenants away from each other and from the rest of the
  services network. In a VLAN zone the site's router does the routing, so it must keep tenants
  apart and away from the rest of the services network itself; ProxCloud's firewall rules do not
  see that traffic (not run on a lab). It cannot be combined with a node that
  translates on the platform bridge: all tenant traffic then has that address, also from subnets with SNAT off.
- **Accept it.** Keep SNAT, give tenants the node addresses to allow, and treat `allowedCidrs` as
  a filter against the outside only: a database is then reachable, at the network level, by every
  tenant of the installation, and its password and TLS are the boundary.

ProxCloud does not check which of the two a site runs, and accepts any `allowedCidrs` that are
networks in canonical form: an entry with host bits (`192.168.0.5/24`) is refused with the form to
write, because Kubernetes 1.36 refuses it on the Service; an entry a database already has stays. The routed
setup was not run on a lab.

A database's replicas spread across `topology.kubernetes.io/zone` as a **hard** anti-affinity
whenever `instances > 1` (CNPG `podAntiAffinityType: required`, the equivalent required
`podAntiAffinity` on every other engine). With fewer zones than instances the surplus pod
stays Pending. A single-node or single-zone site overrides the key with
`config.database.scheduling.zoneKey` (chart value `scheduling.zoneKey`), for example
`kubernetes.io/hostname`. From chart 0.6.2 `config.database.scheduling.antiAffinity: preferred` lets instances
share a machine where there are fewer machines than instances ([several instances on a small
site](#several-instances-on-a-small-site)).

Storage classes named `capacity` or `capacity-*` (HDD-backed NFS) are never offered to
databases: the provider's `storageClasses` list drops them and a create naming one is
rejected.

```mermaid
flowchart LR
    proxcloud["ProxCloud"]
    subgraph dbc["DB cluster (ops-built)<br/>ArgoCD + AppProject proxcloud-dbaas<br/>CNPG, Percona PS, mariadb-op, valkey-op, ..."]
        app["Application pc-d-&lt;id&gt;<br/>(chart database-cluster)"]
        pods["DB pods + PVCs<br/>ns pc-&lt;projectId&gt;"]
        lb["Service pc-d-&lt;id&gt;-lb<br/>(LoadBalancer)"]
    end
    client["Customer app"]
    proxcloud -- "Application CRs<br/>(kubeconfig, SSA)" --> app
    app --> pods
    app --> lb
    client -- "engine port" --> lb
```

Engines (valkey is beta-gated). **Before you offer another one than postgresql and mariadb, read
[what was tried of it](#what-was-tried-of-the-other-engines).**

| Engine | Operator | HA semantics | Client port |
|---|---|---|---|
| `postgresql` | CloudNativePG ≥ 1.29.1 (+ `plugin-barman-cloud` for backups) | `instances` 1/2/3, operator failover | 5432 |
| `mysql` | Percona Operator for MySQL (PS) 1.3.1. **Do not offer it** | group replication, size 1 or 3 | 3306 |
| `mariadb` | mariadb-operator 26.x | replication + chart-owned HAProxy | 3306 |
| `valkey` | valkey-operator 0.9.0 (pre-GA, **beta**) | none: one instance only | 6379 |
| `ferretdb` | FerretDB v2 over a CNPG backend | CNPG instances + stateless frontends | 27017 |
| `opensearch` | opensearch-k8s-operator 3.0.0 (Helm chart 3.0.14) | 3 same-size nodes (all roles) | 9200 (HTTPS) |
| `kafka` | Strimzi 1.4.0 (KRaft, Kafka 4.3.0 and 4.4.0) | dual-role KRaft pool, 3 brokers | 9094 (SASL/SCRAM) |

The compute and storage under a database are **ops-owned**: nothing lands in the customer's
project except the endpoint. Billing therefore carries the full price on the
`database_cluster` resource type (pre-multiplied totals `vcpus_total`/`ram_gb_total`/
`storage_gb_total`). While the endpoint is absent the charge is **deferred, not waived**:
once the endpoint appears the engine back-bills the current cycle's elapsed hours from
creation.

### PostgreSQL extension runtime matrix

| Extension | What the platform offers | What remains unverified |
|---|---|---|
| `pg_stat_statements` | PostgreSQL 18 opt-in, at the creation or [later](#switch-an-option-on-for-a-database). CloudNativePG owns preload and SQL reconciliation; the portal offers an on-demand sample only after checking the native writer function and the selected database login's permissions. The sample excludes SQL text. | Metadata is not proof that sampling will work after a failover, or that the next writer has the same counters. |
| `pg_prewarm` | Manual SQL use only, version 1.2 on the digest-pinned PostgreSQL 18.7 standard-trixie profile with an amd64 writer. No worker, warmup, forced restart, or CloudNativePG reconciliation is requested. | The isolated container probe installed 1.2 and warmed catalog blocks manually without preload. The provisioned app role, failover, patch targets and physical restores were not certified by that probe. Requalify a new image rather than inheriting this cell. |
| `pgaudit` | Stock 18.1, off by default. CloudNativePG manages the preload and SQL objects for the cluster. | Verify the log destination, tenant isolation, failover and recovery with the chosen image and operator. |
| `pg_cron` | SQL 1.6 from a separate, operator-qualified image, [switched on for a database](#switch-an-option-on-for-a-database). FerretDB's copy is unrelated. | Verify scheduler ownership, connection limits, failover and recovery with jobs paused. |
| PostGIS core | SQL 3.7.1 from a separate, operator-qualified image, [switched on for a database](#switch-an-option-on-for-a-database). No raster, topology or other spatial packages are offered. | Verify the GEOS libraries and GDAL/PROJ data, application queries and indexes, cold replacement and recovery. |

### PostgreSQL runtime offers

On database chart `0.8.0` or later, set `config.database.engines.postgresql.runtime` in the
[provider registration](#provider-registration) to advertise a subset of these options. Omit the options you have not
qualified. This example offers pgAudit and PostGIS for the chart's PostgreSQL 18 standard-trixie image on Linux amd64:

```json
{
  "profile": "pg18-standard-trixie-amd64",
  "pgaudit": true,
  "imageVolume": {"kubernetesVersion": "1.36.8", "containerRuntime": "containerd://2.1.0"},
  "postgis": {
    "sqlVersion": "3.7.1",
    "image": "ghcr.io/cloudnative-pg/postgis-extension@sha256:6b65534154a6501c080f8ae695bb8d7cadb08444d8426c1c4cd1a43d3974193b"
  }
}
```

For `pg_cron`, add a `pg_cron` object like `postgis`, with `sqlVersion` set to `"1.6"` and `image` set to your
qualified package's full registry reference including `@sha256:` and its 64-digit digest. A tag alone is not a pin.
Verify signatures, scan the exact packages and keep them available through the backup retention window. Test a read-only
ImageVolume mount on every eligible node type, including replacements. Use the **lowest** Kubernetes and runtime versions
in the pool. Kubernetes 1.35+ defaults to ImageVolume on; set `imageVolume.featureGate: false` if disabled. On 1.33 or
1.34 set `imageVolume.featureGate: true` only after enabling and testing the gate. Use containerd 2.1+ or CRI-O 1.31+
(`cri-o://1.31.0`), in the format of the node's `containerRuntimeVersion`.

**Audit does not require ImageVolume.** Before offering it, route the CloudNativePG instance pods' structured audit
logs on standard output to an access-controlled sink isolated by tenant. Check retention and access with test events:
object and role names can still be sensitive. The chart does not provision a sink. `postgresql.pgaudit: true` records
DDL and role changes only, without statement text, parameter values or client output. This policy covers pgAudit, not
other PostgreSQL logs or a superuser's changes. Set it alongside `postgresql.queryStatistics` in one chart change.
CloudNativePG owns both preloads and their SQL objects across connectable databases; do not issue per-database DDL or
force a second restart. Take a backup first and expect connections to close during a rollout.

The project catalog lists only option names and SQL versions for an open PostgreSQL 18 offer. An absent or incompatible
profile offers nothing. Catalog changes do not install packages, change existing clusters or prove runtime readiness.

### Switch an option on for a database

The database must run PostgreSQL 18 on the standard-trixie image and database chart `0.8.0` or later
(move it with `bump-chart` first and wait until it is ready), and must have a completed backup. A project manager then uses
**Cluster settings** on the **Extensions** tab of the database, or sends
[`SET_POSTGRESQL_OPTIONS`](api.md#postgresql-startup-options) with the options that the location offers:

```json
{"action":"SET_POSTGRESQL_OPTIONS","data":{"options":{"postgis":true,"pg_cron":true},"cronDatabase":"app","confirm":true}}
```

Name all options in one request: every change restarts the instances one after the other and closes open connections.
`data.database.postgresql_options` on the database says when every instance has them.

The portal refuses the change without backups. At a location that has no backup store it tells the customer to ask you; put the options into the values of the
Application yourself, with the image references that you qualified. For pgAudit set `"pgaudit":true` beside `extensions`:

```bash
kubectl -n argocd patch application <database id> --type merge -p '{"spec":{"source":{"helm":{"valuesObject":{"postgresql":{
  "extensions":{
    "postgis":{"sqlVersion":"3.7.1","image":"<registry>/<postgis>@sha256:<digest>"},
    "pg_cron":{"sqlVersion":"1.6","image":"<registry>/<pg_cron>@sha256:<digest>","database":"app"}}}}}}}}'
```

- CloudNativePG 1.29 or later mounts each package read-only on every instance, at `/extensions/<name>`. The chart adds the
  library and data paths of PostGIS and keeps the instances on `amd64` machines. It refuses another PostgreSQL version, the
  Debian 11 images, a package it does not know and an image without a digest; ArgoCD then shows the reason and the
  database runs on unchanged.
- **A mount installs nothing.** When all instances have the package, enable `postgis` on the **Extensions** tab in each logical
  database that needs it, or run `CREATE EXTENSION postgis;` with the `postgres` login. The PostGIS image also holds raster, topology and SFCGAL. They are not qualified: do not use them.
- **`pg_cron` works in one database**, the one in `database` (`app` when it is left out). It must exist. Enable
  `pg_cron` there. At most five jobs run at once, as background workers without a login. The text of a job is not written to the log.
- The portal keeps the options through every other change of the database and refuses a chart or an image that cannot start them.
  Taking an option out of the offer, or a newer image in it, changes no database.
- **To take a package out**, first drop its extension in every database (`DROP EXTENSION postgis RESTRICT;`), `template1` included,
  and only then set its option to `false`. The action looks into every database first and refuses while one still uses the package.
  In a change by hand, where nothing looks, set the key to `null`. Without the library every query that uses it fails. Keep the image in the registry for as long as
  you keep backups from that time.

<a id="an-option-that-does-not-come-up"></a>
**An option that does not come up** reads `FAILED`, for example when a machine cannot get the image of a package. A project manager
sends the option with `false`. This works while the database is not ready, and needs no backup. CloudNativePG does not
replace an instance that never started, so the portal deletes its pod at the next services sync, at most 15 minutes after the
change has reached the `Cluster`. The volume stays, and the instance starts again without the package. An administrator's sync of the project
does it at once. Where the action refuses because the only instance had the package before, or the database was just restored,
make the image available again. Only when nothing in the database uses the package, set its key to `null` in the Application as above.

**A restore gets what the source had at the restored time**, with the same image digests, whatever the location offers now: no
package for a time before it was mounted, and the package for a time before it was taken out. The portal notes the options of
a new database on its Application (`proxcloud.io/postgresql-runtime-history`). It continues that record from the syncs of
ArgoCD that succeeded, at each change of the database through the portal. ArgoCD keeps the last ten syncs, so make one such change (a
parameter, the backup schedule) soon after you switched an option by hand, but only when the sync of the switch has succeeded.

The restore answers `409` and creates nothing when:

- It is not known what the source had at that time: ArgoCD dropped syncs before the portal noted them, or a sync that changed the
  options was running, failed or was ended then. Restore to another time or to the latest state.
- The location cannot start it: the chart is too old, or a node selector of the provider keeps databases off Linux `amd64` machines.
- The record cannot be read, for example after an edit by hand. Repair it, or remove the annotation: the portal then uses what ArgoCD
  still has.

**The jobs of `pg_cron` are paused in every restored database**, because the source may still run the same ones. Look at
`cron.job` in the new database, remove what must not run twice, then clear **Pause scheduled jobs** under **Cluster settings**, or send
`SET_POSTGRESQL_OPTIONS` with `cronPaused:false` and `jobsReviewed:true`. That needs no restart.

### MariaDB LOCALES operator pilot

<a id="mariadb-locales-operator-pilot"></a>
### MariaDB startup plugins

Database chart `0.8.0` offers these **all-instance** profiles on the chart's pinned MariaDB `11.8.10` image on Linux amd64. They are off by default.

| Profile | Bundled library | What it enables |
|---|---|---|
| `locales` | `locales.so` | Compiled-in locales in `information_schema.LOCALES`; does not change locale defaults |
| `metadata_lock_info` | `metadata_lock_info.so` | `information_schema.METADATA_LOCK_INFO` for inspecting metadata locks |
| `query_response_time` | `query_response_time.so` | The five response-time plugins and local response-time histograms; no query text |

The managed service needs read access to individual Kubernetes Nodes when the runtime reports the multi-architecture
image index instead of the amd64 image digest. Upgrade the managed platform to platform chart `0.1.11` or later, or
reapply [the DBaaS RBAC manifest](../deploy/dbaas-cluster/rbac.yaml) on a cluster you run yourself. Neither
`config.database.scheduling.nodeSelector` nor `config.namespacePlacement.nodeSelector` may rule out amd64.

For a managed database, re-pin the database to chart `0.8.0` or later first. Then use the **Plugins** tab of the database, or
[`SET_MARIADB_PLUGINS`](api.md#mariadb-startup-plugins) with the whole list and `confirm:true`. Plan for connections to be interrupted while the operator rolls the instances. An unchanged request does not restart them. Wait for `data.database.mariadb_plugins.status` to be `VERIFIED`; `verified_instances` counts the instances seen running the requested profile. An unavailable instance or an old or failed probe leaves the rollout pending, and an instance that cannot start makes it `FAILED`. The writer endpoint alone is not proof.

For a chart-managed installation, set the same startup intent as Helm values:

```yaml
engine: mariadb
engineVersion: "11.8"
mariadb:
  plugins: [locales, metadata_lock_info]
```

The legacy `mariadb.localesPlugin: true` setting still adds `locales`. The chart preserves other node selectors but requires amd64 for the database pods. It rejects unsupported images, unknown profiles and conflicting `mariadb.parameters`. The operator applies one startup configuration to all instances. A local SQL check on each instance verifies the active plugin entries and, for `query_response_time`, that collection is on. The check uses the operator's local login and reports only the profile check result; it does not change grants, register plugins in SQL or return query data.

To remove a plugin, stop any application use of it, remove it from the list and repeat the confirmed change. To remove all, set `plugins: []` and remove or turn off the legacy flag if using Helm directly. Wait for all instances to verify removal. Removal also works while the profile is `PENDING` or `FAILED`: it is the way back when an instance does not start with a plugin. Do not use `INSTALL SONAME`, uninstall through SQL or downgrade the chart to change the profile. If a plugin was separately registered through SQL, review that registration with the operator before using managed profiles.

A physical restore inherits the source's configured profile, not the currently advertised choices. The profile is a server startup setting, not part of the backup data. A profiled source therefore needs a compatible target chart, version and amd64 placement. An incompatible restore is refused before provisioning the target; a matching restore runs the same all-instance checks.

### What was tried of the other engines

A managed-services platform runs the operators of PostgreSQL and, where you tick it,
[MariaDB](managed-services.md#database-engines-beyond-postgresql), and no other. MySQL, Valkey, Kafka and OpenSearch exist
only where you install the operator yourself, on a database cluster of your own, and list the engine in
`config.database.engines`. FerretDB needs no operator beyond CloudNativePG, so its entry in the catalog is enough to sell it,
also on a platform. [Do not add it with the console's form there](#provider-registration), and give it a price rule: usage
that matches none is billed as zero.

On 2026-12-25 each of these ran on a local Kubernetes cluster with database chart 0.6.4 and the values that the portal
writes. **None ran on a platform or a lab with Proxmox.** ArgoCD, a real load balancer and the growing of a volume were not
part of it. "Machine away" means two minutes without network, or frozen, not without power.

The table is for an engine that you do not offer yet:

| Engine | Offer | Ran with | Versions |
|---|---|---|---|
| `kafka` | `"replicas": [3]` | Strimzi 1.4.0 | 4.3.0, 4.4.0. Not 4.2.x: Strimzi 1.4.0 no longer runs it |
| `opensearch` | `"replicas": [3]` | opensearch-k8s-operator 3.0.0, Helm chart 3.0.14 | 3.3.0, 3.10.1 |
| `valkey` | `"replicas": [1]`, as a cache only | valkey-operator 0.9.0, the newest that takes the chart | 9.0 |
| `ferretdb` | `"replicas": [1]`, one version | CloudNativePG 1.30.2 | 2.5, 2.7 |
| `mysql` | **nothing** | Percona Operator for MySQL 1.3.1 | 8.0, 8.4 |

An entry without `replicas` offers one instance, so write `[3]` for kafka and opensearch. The portal refuses a count that the
offer does not list, at create and in `SCALE_REPLICAS`.

**Where you offer one of them already**, change `replicas` and keep the versions that your databases have: a ferretdb backup
is restored into its own version only, and the portal refuses a version that is not listed. To stop selling an engine that has
databases set [`"closed": true`](#provider-registration).

The operator versions are those that a new cluster was tried with. Nobody tried to move a running operator to them. Strimzi
1.4.0 does not run Kafka 4.2.x: move such databases to 4.3.0 before you update Strimzi.

**kafka**

- With three brokers create, login, a new size, a new password, a plain setting, the upgrade from 4.3.0 to 4.4.0 and the
  delete worked, and a larger disk was asked for on every volume. With `acks=all` and topics of three copies no confirmed
  write was lost when the leader's process was killed or its machine was away; nobody could write for 25 to 31 seconds.
- **Brokers added to a single one do not protect what it had**: its topics and Kafka's own offsets keep one copy. **Brokers
  cannot be removed**: Strimzi keeps all three, the portal shows one, and new topics get one copy.
- `message.max.bytes` and `log.segment.bytes` must be plain numbers of bytes. `2MB` passes the portal, and the database is not
  ready until the value is taken back.
- A new password works after up to 72 seconds. No backups. The client port is not encrypted: SCRAM protects the password, not
  the data.

**opensearch**

- With three nodes create, login, a new size, a setting, the upgrade from 3.3.0 to 3.10.1 and a customer's own user worked. No
  confirmed write was lost when a node's process was killed or its machine was away; the longest pause was 33 seconds.
- **One node is not supported by the operator.** A new size or setting is accepted and never happens. After an upgrade the
  database stays on the old version and refuses new indices. Going from three to one stops at two.
- **A delete leaves the volumes** and the operator's Secret `<id>-dashboards-password`. They go with the namespace, when the
  project's last database is deleted. The passwords of the customer's users go before that: the portal removes its own Secrets
  after each delete (read in the code, not run).
- Every start of a node pulls `docker.io/busybox:latest`: where Docker Hub cannot be reached, none starts.
- The operator's Job for the security configuration fails on every database. Logins work all the same.
- The smallest database of three nodes that was tried has 6 GiB of memory, 2 for each.
- No backups, no larger disk, no new password. Dashboards, single sign-on, the custom domain and index policies were not tried.

**valkey**

- One instance took logins, settings and a new size. **When its process was killed it lost the writes since its last
  snapshot**: 1,068 to 1,220 of about 6,000 in three of four runs. When its memory was full, the kernel killed it: the chart
  sets no `maxmemory`, so nothing is evicted, and the settings `maxmemory-policy` and `maxmemory-samples` have no effect.
- **Several instances are worse than one.** 14 to 25 of 30 writes from outside were refused (`MOVED`, to an address inside the
  cluster). Nothing took over when the primary's machine was away. Going back to one can leave a dead database: do not
  scale one that has three, copy its data into a new one.
- No backups, no new password, no larger disk, no upgrade. Operator 0.10 and later refuse the chart, and the operator's own
  README calls it not ready for production use. A customer's own users were not tried.

**ferretdb**

- With one instance create, login, a new size, a restart, a new password, a backup and its restore to a point in time worked,
  and a larger disk was asked for on the volume.
- With three no confirmed write was lost, but with the primary's machine away writes went on only after it was back (126 and
  163 seconds). **After such a failover or a delete PostgreSQL cannot shut down for up to 30 minutes**: the database is one
  instance short, and a deleted one keeps its processor, memory and disk. Two instances were not tried.
- An upgrade changes the images and leaves the old extension in the database. It worked with the old one; `ALTER EXTENSION
  documentdb UPDATE`, by hand, brings the new one. The console offers the upgrade to every database that is older than a listed
  version, also where that is the only one. So offer one version from the start, and where databases are on 2.5, stay with 2.5.
- There are no settings, and `createUser` is refused. The newest release, 2.7.0, is from November 2025, with
  PostgreSQL 17.6 in its database image: no fix since then is in it.

**mysql**

- **Nobody can log in to a database on a chart before 0.8.0.** The chart asked for `component=haproxy`; the operator's
  proxies carry `component=proxy`, so the Service had no endpoints and the database read `READY` while it refused every
  connection. Pin 0.8.0 on the provider for new databases, then move an older one with
  [`bump-chart`](#chart-pin--platform-update). What lies behind the login was tried on a copy of the chart with this and
  other repairs; the others are not in this release.
- **Every backup fails**, and with repaired backups a restore ends with a new database that is `READY` and empty, or never ready
  ([why](#what-mysql-and-mariadb-still-lack)).
- One instance does not come back after a crash or a new size, until somebody repairs it by hand.
- A delete takes ten minutes and leaves the volume and the operator's Secrets, one with the root password. They go with the
  namespace, when the project's last database is deleted.

**A reader needs the same admission as its writer.** The per-database NetworkPolicy
(`templates/networkpolicy.yaml` rule 1) admits clients on the engine port, and on the proxy's read port 3307 as soon as the
database has a read endpoint and more than one instance — the port the `<id>-lb` Service advertises. Without that second
port every client read was dropped by the namespace's default deny while the address said the reader worked. The client
source filter stays where it is, on the Service (`spec.loadBalancerSourceRanges`), for both ports. With one instance neither
offers 3307. A database made before chart 0.8.0 needs [`bump-chart`](#chart-pin--platform-update) before its reader takes traffic.

**READY says less for opensearch and valkey.** The health check for ArgoCD names the old API group of the OpenSearch operator,
and there is none for `ValkeyCluster`. So `READY` means that the address is there, not that the database is well. Read in the
files, not run.

## Cluster prerequisites (ops, out-of-band)

Everything in `deploy/dbaas-cluster/`: apply order, RBAC + kubeconfig recipe, AppProject
`proxcloud-dbaas`, `argocd-cm` Lua health checks for the engine CRDs, and the pinned operator
install list. Assumed pre-existing on the cluster: MetalLB with the address pool named in
`config.database.lbAddressPool`, a CSI driver with a default StorageClass, and ArgoCD (self-syncing) in
`argocd`.

The Lua health checks are load-bearing: the LB Service's built-in health keeps an Application
`Progressing` until the endpoint is programmed, so ProxCloud never reports READY without an
endpoint — and a missing engine-CRD check would leave Applications Healthy while the database
is degraded.

## Provider registration

Admin UI → System → Cloud providers → Add provider → **Database (DBaaS)**, or `POST
/api/v1/admin/service` with the doc shape documented in
`internal/platform/externalservice/dbaas.go` (`config.provider = "dbaas"`). For a key of `config.database` that is *API only* the console has no field:
[send the whole block back with that key changed](#one-key-of-the-database-block). Fields that matter:

- `secret.kubeconfig` — the DB cluster kubeconfig from `deploy/dbaas-cluster/rbac.yaml`'s
  recipe (token or client-cert only; encrypted at rest, stripped from admin reads).
- `config.argocd.*` — namespace/project/chartRepo/`chartVersion` (pinned, never latest).
- `config.database.engines` — the curated catalog (versions / default / replicas / `beta` / `closed`). `"closed": true`
  takes an engine off sale: a new empty database of it answers `400`, and the console's create form leaves it out.
  Everything an existing database takes goes on, its backups and a restore into a new database included. Close an engine
  instead of removing its entry: without the entry its databases cannot be scaled, upgraded or restored. `"closed": false` puts
  it on sale again; an update that leaves the key out does not change it.
  **On a managed-services platform** the tick **Sell MariaDB** in the settings decides for MariaDB: each apply writes `closed`, and the
  entry when there is none, and a save of the provider does not take that entry out. Any other engine there goes off sale with its entry, as on
  a provider of your own, and so does MariaDB while its operator is one that you installed yourself
  ([details](managed-services.md#database-engines-beyond-postgresql)). The versions and replicas in MariaDB's entry are yours.
- `config.database.mariadbStagingGi` — optional, API only, in GiB: how much of a database
  machine's system disk one backup or restore of a MariaDB database may use for its copies: half of that disk. The portal writes
  it as `mariadb.stagingGi` at create, with `SET_BACKUP`, `CREATE_BACKUP` and a chart bump.
  Absent: the chart's default, 20, which fits a disk of 40 GiB. `0` or `null` takes it away, and the same actions then bring a
  database back to that default. A save in the console does not change it. A chart before 0.7.0 ignores it; from 0.7.0 on it is
  [a limit](#a-mariadb-database-from-chart-070), and a machine with less free disk than this runs no backup. The customer's console says beside
  the size of a MariaDB database how much data its backups work for: a fifth of this value, or 4 GiB when it is absent. Nothing is
  refused for it: a backup that does not fit shows as failed.
  - **On a managed-services platform that runs MariaDB** each run (install, apply, upgrade) writes half of the disk that the
    settings give the `dbaas` machines, and beside it, as `mariadbStagingGiByRun`, the figure it wrote. So the figure follows a
    later change of the disk. **One that you set by hand stays**: a run changes only a figure that is the one of the run before.
    To have the platform's again, [set `mariadbStagingGi` to `0`](#one-key-of-the-database-block) and apply. A run and a save at the same moment do not take each
    other's figure back: a save that sends the two keys as an earlier run wrote them leaves the ones that are stored now.
  - **On a database cluster you run yourself** nothing reads the size of the disk: [set it](#one-key-of-the-database-block).
- `config.database.lbAddressPool`, `config.database.scheduling.zoneKey`,
  `config.database.storageClasses` — the MetalLB pool, the replica spread key and the storage
  allowlist (see Networking on Proxmox).
- `config.database.scheduling.antiAffinity` (`required`, the default, or `preferred`) and
  `config.database.scheduling.machines` (how many database machines there are for certain) — optional, API
  only: how strict the spread is ([several instances on a small site](#several-instances-on-a-small-site)).
  Another value of `antiAffinity` is refused when the provider is built.
- `config.database.limits` (`maxCpu`, `maxMemoryGiB`, `maxStorageGiB`) — optional, API only (a form
  save keeps it): the largest size of one instance that a create, `RESIZE`, `RESIZE_STORAGE` and the
  `SET_AUTOSCALE` ceilings accept, the most the autoscale tick grows a database to, and the
  `databaseLimits` the database service shows. A key that is absent or 0 takes its default: **32**
  vCPU, **128** GiB memory, **2048** GiB storage. The installer registers the provider without the
  block, so the defaults apply. The project quota does not count databases (they run on ops-owned
  nodes), so on a cluster tenants share these limits are the only bound: set them to what one
  database may take of the database nodes. A database already above a limit keeps running; it
  cannot be resized upward, by `RESIZE`, `RESIZE_STORAGE` or the autoscale tick, until the
  operator raises the limit.
- `config.database.backup` + `secret.backupAccessKey` / `secret.backupSecretKey` — the S3 store
  (see Backups and restore). For a platform-managed store (`platformManaged: true`) the row secret instead
  holds the internal store's admin credential (`secret.backupAdminAccessKey` / `secret.backupAdminSecretKey`),
  sealed and never in config; the portal uses it to create each project's limited backup user.
- `config.database.backup.adminApiUrl` + `secret.backupAdminAccessKey` / `secret.backupAdminSecretKey` — for an
  operator's **RustFS** store (from v0.19.1; the console form keeps them, the API sets them): its admin API as the
  portal reaches it, and its root key. The portal then gives each project
  [a backup key of its own](#one-key-for-each-project-on-an-operators-store). The installer sets all three. An address
  without the two keys is refused when the provider is built. For an address behind a private CA put the CA's PEM in
  `config.database.backup.caCert`.
- `config.namespacePlacement` (`nodeSelector`, `tolerations`) — optional, API only (a form save keeps
  it). A `pc-db-*` namespace gets the `scheduler.alpha.kubernetes.io/node-selector` and
  `…/defaultTolerations` annotations and the label `proxcloud.io/platform-role: dbaas`, so the API
  server puts every new pod there on that node group, whatever the chart renders. It needs the
  `PodNodeSelector` and `PodTolerationRestriction` admission plugins on the DB cluster's API server;
  without them the annotations do nothing. Absent: nothing is stamped. A selector that is not label
  keys and values, or a toleration the API server would refuse, is refused when the provider is
  built: the API server checks the annotation on every pod create, so it would refuse every pod there.
- `config.database.egressFence: true` — optional, API only (a form save keeps it). A `pc-db-*`
  namespace gets the CiliumNetworkPolicy `proxcloud-default-egress`: its pods reach only their own
  namespace, kube-dns on 53 and the API server on 6443 (what CloudNativePG needs), so a tenant with a
  shell in its database pod cannot reach etcd, the kubelets, the Proxmox API or ArgoCD. It needs
  Cilium and `get`, `create` and `patch` on `ciliumnetworkpolicies` for the provider ServiceAccount,
  from `deploy/dbaas-cluster/egress-rbac.yaml`: without them attaching a project and every
  database create fail with 403. The API server of the database cluster has to listen on 6443. Setting the key back to false leaves the policies in place; delete
  them by hand. With the platform-managed backup store (`platformManaged` and `platformInstallationId` on the
  provider) the fence admits the internal store's namespace (`config.database.backup.storeNamespace`, from the
  BOM's `objectstore-internal` component — not a hard-coded name) on 9000/TCP, and the CloudNativePG
  barman-cloud plugin server in `cnpg-system` on 9090/TCP (the CNPG-I lifecycle endpoint the operator calls; the
  instance-side barman-cloud sidecar in the database pod uploads directly, so the database-pod rule is kept until
  the lab drill traces the path). Any other object store is not admitted by `true`, so a provider
  that sets it together with
  `config.database.backup` is refused when it is built: behind the fence every PostgreSQL pod's WAL
  archiving would fail until `pg_wal` fills its volume. Use `"public"` there.
- `config.database.egressFence: "public"` — the same fence with two things open, and what the installer sets
  ([below](#where-a-database-may-connect-to)).
- The placement is stamped on a namespace when it is next ensured: a project's first attach to the
  provider, a new database create, or backups turned on for an older database (see Backups and
  restore). A project attached before the key was set keeps its namespace as it is until then, and pods
  already running are not moved. The fence is also written at every provider sync, into the namespace of every project
  that has a database.
- `config.services.database.<region> = true` — un-hides the client Databases surface and
  enables the sync.

Seed example: `deploy/seed/external-service-dev.json` (`svc-dbaas-dev`). It is for development and lists every engine: take
the offers from [the table above](#what-was-tried-of-the-other-engines), not from there.

### Where a database may connect to

The administrator of a database can make it open connections: with foreign data wrappers, `dblink`, a subscription or
`COPY … FROM PROGRAM`. Its pod runs on the database cluster. With `config.database.egressFence: "public"` the pods of a
`pc-db-<projectId>` namespace reach only:

- the other pods of the same project's databases;
- the DNS (kube-dns) and the API server (port 6443) of the database cluster;
- the address and port of `config.database.backup.endpoint`, also where it is private, and the barman-cloud plugin server;
- every public IPv4 address, except `config.network.blockedCidrs` and `peerBlockedCidrs` of all Proxmox providers.

Private, loopback, link-local (the metadata address), shared and multicast ranges, all IPv6 and the machines and other
Services of the database cluster are refused. Connections **to** a database are not affected, and no database restarts.
The load balancer address of another database is private as a rule, so it is refused too: a database reaches another one of the
**same project** at the name `<id>-lb` and its usual port.

The installer sets the key and the right for it: on a new site, and on an existing one with `make upgrade`, where the provider has no
`egressFence` yet. `false` there is your word and stays. With several database providers on the site's backup store it sets none.
On a database cluster you run yourself, which needs Cilium and an API server on port 6443:

1. Apply `deploy/dbaas-cluster/egress-rbac.yaml`.
2. Set the key ([the whole block has to be sent](#one-key-of-the-database-block)). The next provider sync fences the projects that exist.

The backup store must have an address outside the database cluster. The name of a Service there is refused when the provider is built.
An address that MetalLB announces **from the database cluster itself** cannot be checked by the portal, and backups to it would
stop: leave the key out on such a site. The portal looks the store's name up at every sync. When it has no address the policy stays as it was.

The page of the provider (**Cloud providers**) says when the key is not set. When a policy could not be written, the log of the
provider sync has the error. To look by hand: `kubectl -n pc-db-<projectId> get ciliumnetworkpolicy proxcloud-default-egress -o yaml`.

### One key of the database block

An update of the provider replaces the whole `config.database` block. **A body with one key in it deletes the others**: the
engines on offer, the backup store, the storage classes, the address pool, the limits and the egress fence. The answer is `200` all the
same. After that no database can be made, backups cannot be turned on or changed, and on a managed-services platform an apply does not bring
back all of it. So read the block, change the one key and send everything back:

```sh
# AUTH='Authorization: Bearer <operator token>', API=<api url>/api/v1, ID=<id of the databases provider>
curl -fsS -H "$AUTH" "$API/admin/service/$ID" \
  | jq '{config: {database: (.data.config.database | .mariadbStagingGi = 20)}}' \
  | curl -fsS -X PUT -H "$AUTH" -H 'Content-Type: application/json' -d @- "$API/admin/service/$ID"
```

A key further down goes the same way, for example `.scheduling.antiAffinity = "preferred"`. Only `mariadbStagingGi`,
`mariadbStagingGiByRun` beside it, and the `closed` of an engine stay when an update leaves them out, and on a managed-services platform
the entry of MariaDB that a run wrote. The provider's form in the console sends the whole block by itself.

## Lifecycle

```mermaid
sequenceDiagram
    participant C as Customer
    participant S as ProxCloud
    participant A as ArgoCD (DB cluster)
    participant OP as Engine operator
    C->>S: Read database / list databases
    S->>A: Read Application + LB Service
    S-->>C: Status + endpoint
    C->>S: GET_CONNECTION_INFO
    S->>A: Read operator secret + LB ingress on demand (never stored)
    C->>S: Action (resize, scale, upgrade, ...)
    S->>A: Patch the Application values
    A->>OP: Render + sync chart
    C->>S: Delete database
    S->>A: Delete Application (resources-finalizer cascades)
    S->>OP: Delete the operator's object (postgresql, mariadb)
```

- **Create** — client `POST /project/{id}/cloud` `{type: DATABASE_CLUSTER, data: {name,
  engine, version, replicas, cpu, memoryGiB, storageGiB, storageClass?, allowedCidrs, beta?,
  readEndpoint?, dashboards?, sso?, restoreFrom?}}`. A version out of support (PostgreSQL 14, MariaDB 10.6) answers `400` with
  `errors.details.reason` = `version_retired`, unless `restoreFrom` is set. A new PostgreSQL database where the provider
  pins a database chart before 0.6.0 answers `409`: such a chart has only images on Debian 11, which get no more fixes. The
  operator sets a newer chart version on the provider (on a site of the installer, [`make services` and `make upgrade` do it](#chart-pin--platform-update)); a restore and the other engines are not affected. Nothing is placed on a tenant network, so
  there is no network id to send. `cpu`, `memoryGiB` and `storageGiB` are whole numbers from 1 up
  to the provider's limit (by default 32, 128 and 2048); outside that the answer is `400`, for
  example `database: cpu must be a whole number from 1 to 32`. `restoreFrom` recovers another database of the project into
  the new one (see Backups and restore). `name` is a free label for people: it is trimmed, and
  an empty one, one over 64 characters or one with a control character answers `400`; it need
  not be unique, so a project can hold two databases of one name. The identity is the resource `id` of the answer, which every action and the
  delete take; `restoreFrom` names its source by that row's `externalId` (`pc-d-…`). Nothing
  looks a database up by its name.
- **Sync** — `syncjob.syncDbaasService` (every 15 minutes, gated on the `database` toggle)
  reconciles the project's `DATABASE_CLUSTER` rows from Applications labeled with the project
  id, plus the LB Service address. A list of the project's databases and a read of one database
  (`GET /project/{id}/cloud/{resourceId}`) run the same reconcile first, the read for the
  database's own service only, so both answer the status, the endpoint and the settings the
  cluster has now. It is best effort: when the database cluster cannot be read, the cached row is
  the answer, and the API log has the warning `dbaas: live database list refresh` (a provider
  whose configuration or kubeconfig does not load is skipped without that line). A row whose
  database the cluster's list does not hold is archived, and a read of that database answers
  `404`, once the row is two minutes old. The two minutes are there because the list is read
  before the rows: a database created in between would lose the row, and the id, its create
  answered. A database removed from the cluster by other means therefore stays listed while its
  row is younger than two minutes, and one whose row was archived and that is on the cluster
  again (put back by hand, for example) is listed again, under a new id, only at the first
  refresh two minutes after the archive.
- **Actions** — `GET_CONNECTION_INFO` (secret + LB read on demand, never stored),
  `RESIZE {cpu,memoryGiB}`, `RESIZE_STORAGE {storageGiB}` (grow-only), `SCALE_REPLICAS {replicas}`
  ([several instances on a small site](#several-instances-on-a-small-site)),
  `UPGRADE {version}` (catalog-gated, upward-only vs live values; off for valkey and mariadb),
  `UPDATE_SYSTEM_IMAGE {rebuildIndexes?}` (postgresql only: a database on Debian 11 to the image on Debian 13, same major, after a
  [look into every logical database](managed-postgresql-version-baseline.md#update-in-place-the-owner)), with
  `GET_INDEX_DEFINITIONS`, `RETRY_INDEX_REBUILD` and `LEAVE_INDEX_OUT {database, name}` for the indexes it could not create again,
  `RESTART`, `REBUILD_INSTANCE {instance}` (postgresql and ferretdb:
  [an instance that does not follow its primary](#an-instance-that-does-not-follow-its-primary)),
  `RESET_PASSWORD` (returned once), `SET_ALLOWED_CIDRS`, `SET_SSO` (opensearch only:
  Dashboards OIDC against a **public** IdP client — no client secret is ever stored; from v0.19.1 its three URLs must be
  full `http` or `https` URLs, and no value may have a line break, a quote or a space, but for the single spaces between the
  words of `scope`; the `sso` of a create is checked alike),
  `SET_AUTOSCALE` (below), and the day-2 set: `MANAGE_ACCESS {databases, users, roles?, expected?}`
  (declarative logical databases and users for postgresql / mariadb / valkey (users only) /
  opensearch; from v0.19.1 `true`, `false`, `yes`, `no`, `on`, `off`, `y`, `n` and `null` are no names, except on opensearch;
  a postgresql user name cannot start with `pg_` or `cnpg_`, which PostgreSQL and CloudNativePG keep for their own roles;
  new passwords are returned once; with `expected: {databases, users}`, the lists as they were read, a change over other
  lists is a `409`), `RESET_USER_PASSWORD {username}`, and for postgresql `LIST_UNMANAGED_USERS` and
  `REMOVE_UNMANAGED_USER {username}` ([a removed PostgreSQL user](#a-removed-postgresql-user)),
  `GET_LOGS {lines?}` (tail of every pod's engine log), `SET_PARAMETERS {parameters}` (the
  whole desired runtime-settings set, allowlisted per engine in `parameters.go`; a request
  without `parameters` answers `400`, `{}` clears every setting; a value is a string, and an
  `int`, `float` or `duration` setting also takes a JSON number: `{"random_page_cost": 1.1}` is
  read as `"1.1"`; a JSON number is taken by its value (`1e3` as `1000`, `200.0` as `200`,
  `1e-400` as `0`) and must be whole for an `int` or a `duration`; a number in a string is a plain
  decimal, `-` the only sign, no leading zero, exponent, underscore, `NaN` or `Inf`, and whole for
  an `int` or a `duration`; a `bytes` size is such a string with an optional `kB`, `MB` or `GB`;
  the `kind` of a setting says how the value is read; for kafka write a `bytes` size
  [without a unit](#what-was-tried-of-the-other-engines)),
  `SET_READ_ENDPOINT {enabled}` (postgresql: a second LB `<id>-ro-lb` serving replicas;
  mysql/mariadb: port 3307 of the existing proxy), `SET_BACKUP`, `CREATE_BACKUP`,
  `LIST_BACKUPS` (below), `SET_INDEX_POLICIES {policies}` (opensearch retention) and
  `SET_CUSTOM_DOMAIN {domain, certPem, keyPem, caPem?}` (opensearch BYO certificate on
  Dashboards). Engine-gated via `dbaas.Capabilities`. Some wait or are refused:
  [actions a database does not take now](#actions-a-database-does-not-take-now),
  [what a MariaDB database does not take](#what-a-mariadb-database-does-not-take).
- **Delete** — notes the wish on the database's marker Secret, then deletes the Application; the ArgoCD
  resources-finalizer cascades the chart. For postgresql and mariadb the portal also deletes the object of the operator
  ([why](#a-deleted-database-that-goes-on-running)). A MariaDB database's volumes go after that, for this note alone
  ([below](#the-volumes-of-a-deleted-mariadb-database)). The
  periodic sweep (the [maintenance job](jobs-scheduling.md#maintenance-jobs) `databaseSweep`, every 15 minutes) then, once the last pod has stopped, sets the day on which the database's backups leave the platform's own store
  ([when](#when-backup-files-leave-the-store)), reaps the marker, auth, backup-credential and customer-user secrets and
  GCs the emptied namespace. When the marker Secret was removed by hand, the delete makes it again first, if the Application is
  the one of this database. A database of a [registered lifecycle](#database-lifecycle-registration) still needs the operator then. Project teardown also removes the namespace of a project that never had a database, once nothing is pending and no Application of the project is left.

### Where a database's disk is, and VM id 9999

On the managed platform a database's volume is a proxmox-csi disk named `vm-9999-pvc-<uuid>` on the
platform's boot store, attached to the node VM its pod runs on. To Proxmox a disk with that name
belongs to VM 9999, though ProxCloud creates no such VM. If a guest of your own has the id 9999,
**never destroy it with "Destroy unreferenced disks owned by guest" ticked**
(`qm destroy 9999 --destroy-unreferenced-disks 1`): Proxmox removes every disk named `vm-9999-…`,
which are the databases' volumes (and Kamaji's etcd). The managed-services Check (`csi-vmid`) and the
provider's Test connection warn on such a site; see
[managed-services.md](managed-services.md#vm-id-9999-and-the-csi-volumes). Not tried on a lab.

### A deleted database that goes on running

ArgoCD deletes the customer's logical databases, users and grants first, and the database itself last. The operators of MariaDB and
PostgreSQL drop each of them on the running server before they let its object go. So the delete never ended when the server
did not take the change: a MariaDB database that was not ready, a PostgreSQL database whose primary did not run, and also a
healthy PostgreSQL database while a client was connected to a logical database that was added under **Databases & users**. The
database had left the console, and its instances kept their memory and volumes.

From v0.18.0 the portal deletes the operator's object itself (`mariadbs.k8s.mariadb.com` or `clusters.postgresql.cnpg.io`, named
`<id>`), right after the Application, and every sweep does it again while the Application is still there. The operators then let the
others go. On a local cluster with ArgoCD the Application was gone within seconds, with the database not ready, with a client connected and
with its machine lost.

- **Only when the delete was asked for through the portal**, by the note on the marker that the
  [volumes of MariaDB](#the-volumes-of-a-deleted-mariadb-database) need too, and only once the Application is being deleted. The object
  of a database that goes on is never deleted, nor that of an Application that somebody else deletes.
- **What goes and what stays is as before.** A PostgreSQL database's volumes go with its `Cluster`, those of MariaDB with the sweep.
  The files of the backups stay [as long as they did](#when-backup-files-leave-the-store).
- **The Application can be gone before the last pod.** While a pod of the database is left, the sweep keeps the marker, the credentials of the
  backups and the project's namespace, sets no day for the backups, and a deletion of the whole project waits: PostgreSQL still archives
  the end of its log then. A pod on a lost machine, and its volume, go when the machine is back, or when its `Node` object is deleted.
  Until then the project takes new databases as usual. If ArgoCD deletes the `Cluster` before the portal does, the
  Application of a PostgreSQL database waits for such a pod too.
- **The right it needs:** `delete` on these two objects. A managed-services platform gets it with platform chart 0.1.9. On a
  database cluster you run yourself, apply [rbac.yaml](../deploy/dbaas-cluster/rbac.yaml) again. Without it a delete works as
  before, and the API's log says `a deleted database that is not ready, or that clients are still connected to, can go on running`.
- **A database that was deleted before the update to v0.18.0 and still runs** has no note, so the portal leaves it alone. This lists every
  Application that waits:

  ```bash
  kubectl -n argocd get applications -l app.kubernetes.io/managed-by=proxcloud \
    -o custom-columns='ID:.metadata.name,DELETED:.metadata.deletionTimestamp,ENGINE:.spec.source.helm.valuesObject.engine,NAMESPACE:.spec.destination.namespace' | grep -v '<none>'
  ```

  Look that it is the one that was deleted. You can then write the note yourself. **The note is the order to delete the data for good**: the volumes
  go, and on the platform's own store the files of its backups too, after 30 days, because an old marker does not say how
  long the database kept them. Copy what you still want first:

  ```bash
  kubectl -n pc-db-<project> annotate secret <id>-marker proxcloud.io/delete-requested-at=$(date -u +%FT%TZ)
  ```

  With the right above, the next sweep deletes the operator's object, and the Application goes once the operator has let the others go. A `MariaDB` object
  that already has the finalizer `foregroundDeletion` still waits after that:
  [what holds it](#the-volumes-of-a-deleted-mariadb-database). So does a PostgreSQL `Cluster` with that finalizer and a pod on a lost machine.

Of the other engines only opensearch has objects that wait like this (users, roles and index policies). Nothing was changed for it.

### A database that runs for a deleted project

A create that was cut can leave a database that has no row in the portal. A deletion of its project now finds it on the cluster and
deletes it like the others. While a database of the project is left, the project stays in deletion, and its page for operators
names the Application.

Before, such a project could end as deleted and its database went on, billed to nobody. The portal does not delete one of those by
itself. Each sweep writes `a cluster or database still runs for a project that is deleted or unknown` to the API's log, with the id
(`application`) and the `project`. A portal that was restored from an older backup writes it for projects that are only newer than the
backup, so make sure first that the project is really gone. Then look at the database:

```bash
kubectl -n argocd get application <id> -o custom-columns='ID:.metadata.name,CREATED:.metadata.creationTimestamp,ENGINE:.spec.source.helm.valuesObject.engine,NAMESPACE:.spec.destination.namespace'
```

**These two commands delete its data for good.** The first one is the order to delete the volumes and, on the platform's own store, the
files of the backups after 30 days. Copy what somebody still needs first:

```bash
kubectl -n pc-db-<project> annotate secret <id>-marker proxcloud.io/delete-requested-at=$(date -u +%FT%TZ)
kubectl -n argocd delete application <id> --wait=false
```

The sweep removes the Secrets and the namespace after it.

### A deleted database after a restore of the portal

After a [restore of an older portal database](portal-database-backup.md#after-a-restore-of-an-older-database), a delete that was under way
can stop. Each sweep then logs `database <id>: check Services: cloud: database cleanup does not match its archive`, and a deletion of
the project waits with `managed-database releases failed or could not be read`. The marker Secret names the delete it belongs to, and the restored
portal does not know that delete.

**The repair ends in a deletion that cannot be undone**: the sweep deletes the volumes of a MariaDB database that are left, and sets the day on which the backups
go. The marker alone does not prove that anybody wanted it: the portal writes the note before it deletes, and the delete can fail after that. So
**stop, and change nothing, when one of the checks below has no answer or a different one.** Everything then stays as it is.

**Not for a database of a [registered lifecycle](#database-lifecycle-registration).** If the first command below shows `proxcloud.io/database-create-operation`, stop here.

1. Read the marker, and write down its labels and notes:

   ```bash
   kubectl -n pc-db-<project> get secret <id>-marker -o jsonpath='{.metadata.uid}{"\n"}{.metadata.labels}{"\n"}{.metadata.annotations}{"\n"}'
   ```

   `proxcloud.io/delete-requested-at` has to be there, with a time after the backup.
2. Find a proof of the delete **outside the marker**. If you still have the database that you replaced, ask it:

   ```bash
   psql -d proxcloud -c "SELECT doc->>'type' AS type, doc->>'deletedAt' AS deleted, doc->'databaseCleanup' AS cleanup, doc->'data' AS data
     FROM \"cloudResourceHistory\" WHERE doc->>'externalId' = '<id>'"
   ```

   It has to be one `DATABASE_CLUSTER` row with a time of deletion, and these have to agree with the marker:

   | `cleanup` | Marker |
   |---|---|
   | `projectId`, `serviceId` (the provider) | labels `proxcloud.io/project`, `proxcloud.io/service` |
   | `engine` | note `proxcloud.io/engine` |
   | `operationId`, `applicationUid` | notes `proxcloud.io/cleanup-operation`, `proxcloud.io/cleanup-application-uid` |
   | `markerUid` | the first line of step 1, and note `proxcloud.io/cleanup-marker-uid` |

   Without that database, get it in writing from an owner of the project: the database by its name, engine and project, that it was to be deleted, and when. Compare this with the marker and with the
   row of the database in the backup.
3. Check how long the backups stay: `proxcloud.io/backup-retention-days` on the marker has to be the number of days that the customer had for this database (`0`: it
   had no backups). Look it up in the same source as in step 2. The [day of the backups](#when-backup-files-leave-the-store) is counted from it.
4. Run the services sync once, and look that the portal does not list the database any more.
5. Nothing of the database may run any more. Take the namespace of Argo CD from `config.argocd.namespace` of **this** provider (`argocd` if it is not set), and
   the kind of the engine from the table. An error is no answer: only `NotFound` counts.

   ```bash
   kubectl -n <argo namespace> get application <id>
   kubectl -n pc-db-<project> get <kind> <name>
   kubectl -n pc-db-<project> get services,pods,pvc,secrets | grep -- <id>
   ```

   | Engine | Kind | Name |
   |---|---|---|
   | `postgresql` | `clusters.postgresql.cnpg.io` | `<id>` |
   | `ferretdb` | `clusters.postgresql.cnpg.io` | `<id>-pg` |
   | `mariadb` | `mariadbs.k8s.mariadb.com` | `<id>` |
   | `mysql` | `perconaservermysqls.ps.percona.com` | `<id>` |
   | `valkey` | `valkeyclusters.valkey.io` | `<id>` |
   | `opensearch` | `opensearchclusters.opensearch.org` | `<id>` |
   | `kafka` | `kafkas.kafka.strimzi.io` | `<id>` |

   The last command may show only Secrets, and for MariaDB the volumes `storage-<id>-0` and up.
6. For MariaDB, check whose these volumes are. Each has to belong to this database alone: label `app.kubernetes.io/instance` is `<id>`, it was made before `proxcloud.io/delete-requested-at`,
   no pod uses it, and its volume names this claim:

   ```bash
   kubectl -n pc-db-<project> describe pvc storage-<id>-0
   kubectl get pv <volume of the claim> -o jsonpath='{.spec.claimRef.namespace}/{.spec.claimRef.name} {.spec.claimRef.uid}{"\n"}'
   ```

7. Only when all of this agrees, take the four notes that bind the marker to the unknown delete off it, and nothing else:

   ```bash
   kubectl -n pc-db-<project> annotate secret <id>-marker proxcloud.io/cleanup-row- proxcloud.io/cleanup-operation- \
     proxcloud.io/cleanup-application-uid- proxcloud.io/cleanup-marker-uid-
   ```

The next sweep checks the Application, the Services and the pods again. Then it finishes the delete: the volumes of MariaDB, the Secrets, the day for the
backups, and the marker last. The project's deletion goes on at its next attempt.

**Do not delete the marker or the Secrets by hand.** Only the marker still knows that there are backups to remove.
Tested with a fake Kubernetes API, not on a cluster.

### The volumes of a deleted MariaDB database

mariadb-operator keeps the volumes of a deleted database for good. From v0.18.0 the periodic sweep deletes them, `storage-<id>-0`
and up, once the Application and the load balancer's Service are gone. Before, they stayed, with the data, as long as the project had
another database.

- **Only when the delete was asked for through the portal**, which it notes on the database's marker Secret
  (`proxcloud.io/delete-requested-at` on `<id>-marker`). When a delete answers an error and the database goes on, a sweep takes the note back
  after ten minutes; until then the delete may still arrive. An Application that was lost or removed by hand takes no data along:
  the volumes, all of the database's secrets and the project's namespace stay, and the API's log says at each sweep `a MariaDB
  database is gone without a delete`. If it is to go for good, with its backups on the platform's own store, write the note yourself, and the next
  sweep takes the rest:

  ```bash
  kubectl -n pc-db-<project> annotate secret <id>-marker proxcloud.io/delete-requested-at=$(date -u +%FT%TZ)
  ```

  A database that was deleted in the minutes before the upgrade to v0.18.0, or during it through an API pod of the old version, has no note
  either and is kept the same way.
  Deleting the whole project still removes everything.
- **ArgoCD deletes a MariaDB database in the background**: the delete changes the Application's finalizer to
  `resources-finalizer.argocd.argoproj.io/background`. For several instances the operator makes a ClusterRoleBinding
  `<id>-<namespace>-<uid>:auth-delegator` that names the MariaDB object as its owner, and Kubernetes never collects a cluster-wide object
  of an owner in a namespace. In the foreground, ArgoCD's default, such a delete never ends (seen on a local cluster), and the marker, the
  volumes and the project's teardown wait with it. That ClusterRoleBinding stays behind, for a service account that is gone.
  An Application that was deleted by hand, or before v0.18.0, can hang like this: its MariaDB object has the finalizer `foregroundDeletion`
  and nothing else left. Removing that ClusterRoleBinding should let it go; this was not tried.
- **The right it needs:** `get` and `delete` on volume claims, which the
  [rebuild of an instance](#an-instance-that-does-not-follow-its-primary) needs too: platform chart 0.1.6 or later, or
  [rbac.yaml](../deploy/dbaas-cluster/rbac.yaml) applied again on a cluster of your own. Without it the volumes stay, and with them the
  marker, all of the database's secrets and the project's namespace, also after the project's last database. The log says so, and each sweep
  tries again. A MariaDB create that stopped half-way, and a database of any engine that was deleted before v0.18.0 and not swept yet, leave
  their secrets in the same way until the right is there. The deletion of a whole project does not wait for it: its namespace takes
  everything along.
- **Volumes of databases deleted before v0.18.0** have no marker any more. They stay until the project's last database is deleted, and go
  with its namespace then. This lists the volumes of MariaDB and the databases that are there; a volume whose id is not in the second
  list is a leftover, or of a database that the log names as gone without a delete:

  ```bash
  kubectl get pvc -A -l app.kubernetes.io/name=mariadb
  kubectl get mariadbs.k8s.mariadb.com -A
  ```

  The `<id>-root` secret beside such a volume is the only thing that can open its data. Delete both, or none.

## Backups and restore

Backups are optional per provider: `config.database.backup` names **any S3 endpoint** (RustFS
on the Standard tier, Ceph RGW on the Full tier; plain `http://` works) and the credentials
ride in the provider secret (`secret.backupAccessKey` / `secret.backupSecretKey`). Without an
endpoint and bucket the whole backup surface (capability, UI, CRs) is off. The location is the
operator's choice; customers only pick a schedule and a retention. A project reads which it is
on the database service of `GET /api/v1/project/{id}/service`: `databaseBackupConfigured`. Where
that is `false`, `SET_BACKUP` and `CREATE_BACKUP` answer `400 this location has no backup object
store configured`, and `LIST_BACKUPS` answers an empty list: a database there has no backups. The engine is
asked first: for one without backups all three answer `400 engine <engine> does not support backups`, with a
store or without.

Operator-configured stores do not advertise a managed policy. On the platform-managed store every
backup-capable engine the provider offers (postgresql, ferretdb, mariadb, mysql) gets the policy, the
project's bucket and its credentials; [what mysql and mariadb still lack](#what-mysql-and-mariadb-still-lack)
lists what does not work for them yet. For this store, the console expects `databaseBackupPolicy` on the
service and `backup.policy` on the database to agree on `platform-db-v1`. PostgreSQL databases created before
that value carry `platform-postgresql-v1` on their Application; it means the same policy and nothing has to be
migrated. An `unavailable` policy makes the settings read-only and excludes that database from the restore
picker. The policy of the location with `backup.enabled: false` means that backups are available and not turned
on for that database (below). These fields describe configuration, not a completed backup. The engine catalog
never disables the provider: a database of an engine without backups gets no backup block and no policy, and a
provider that offers no backup-capable engine reports `unavailable`. A platform run's Databases provider opts
in (`config.database.backup.platformManaged` with `config.platformInstallationId`, endpoint the internal
store's in-cluster Service in the BOM's store namespace, bucket `cnpg-backups` as the **base name** each
project's own bucket is derived from, `config.database.backup.storeNamespace`, and the internal store's admin
credential in the row secret); setting the field in an operator provider's JSON cannot enable it. An
operator-configured store keeps its own bucket and prefix exactly as configured.

**Per-project isolation on the platform-managed store.** Every project gets its own bucket on the internal store,
`<bucket>-<projectId>` (`client.BackupProjectBucket`; with the default base that is `cnpg-backups-<projectId>`, 37
characters), created and versioned by the portal together with the project's limited IAM user
(`cnpg-backup-<projectId>`, from `client.EnsureProjectBackupUser`), created once per (project, provider) and
re-asserted on use by the portal (`dbaascred.Repo.Ensure`): the stored key pair is set on the user again whenever a
database needs a backup, so a store that lost the user (object storage off then on, or Remove then apply) matches
the record, and a new secret is minted only when nothing is stored. The user cannot create or delete buckets; its
canned policy allows what the engines' backup tools need (barman-cloud, mariadb-operator, xbcloud and the Percona
operator) on the project's own bucket only — `s3:ListBucket` (with no
`prefix` condition: RustFS 1.0.7 authorizes `HeadBucket`, which barman calls first and which carries no prefix, as
`s3:ListBucket`), `s3:GetBucketLocation`, `s3:ListBucketMultipartUploads`, `s3:ListBucketVersions` on
`arn:aws:s3:::<bucket>-<projectId>`, and the object actions (`GetObject`, `PutObject`, `DeleteObject`,
`AbortMultipartUpload`, `ListMultipartUploadParts` and the versioned forms) on `arn:aws:s3:::<bucket>-<projectId>/*`
— and explicitly denies bucket create/delete and bucket-configuration writes (policy, versioning, Object Lock, ACL,
lifecycle, CORS, encryption, tagging, logging, notification, public-access-block, replication) on every bucket. The
database's backups land under `<databaseId>/` (postgresql, ferretdb) or `proxcloud/<databaseId>/` (mariadb, mysql) in
that bucket (no project prefix); `proxcloud/<databaseId>-binlog/` is set aside for a mariadb binlog archive.
The secret key is sealed at rest
in the portal database (`dbaasBackupCredential`, keyed by project and provider) and written only into that
project's own per-database backup Secrets. There is no shared backup user, and the internal store's root key never
reaches a project namespace or an API answer. Project teardown, once the project's databases are gone, removes
`cnpg-backup-<projectId>` and its policy from the store, then the credential record; the project's bucket stays, and the
backups in it leave [as those of any deleted database](#when-backup-files-leave-the-store). If the store refuses, the record stays and teardown
retries. A shared `cnpg-backups` bucket created by an earlier platform candidate is unused: platform-managed
backups never write to it. An installer-registered backup store is an operator-configured store (no
`platformManaged`) and keeps its own `cnpg-backups` bucket and `backups` prefix as before.

#### One key for each project on an operator's store

On an operator's store all projects share one bucket and prefix. A customer who is superuser of a database can read the
backup key of that database, so the key must reach the backups of that project only.

- **With `config.database.backup.adminApiUrl`** (RustFS; the installer sets it from v0.19.1) each project has its own user
  `cnpg-backup-<projectId>-<providerId>`, made by the portal and sealed in `dbaasBackupCredential` like the ones above. Its
  policy names the folders of the project's own databases, `<prefix>/<databaseId>*`: read, write and delete there, and
  nothing in another folder. It cannot shorten or bypass the retention of an object, and it cannot change the bucket.
  Bucket and prefix stay as they are, so the chain of backups and point-in-time recovery go on, and a restore reads its
  source's folder with the same key.
- **Databases that are there get their project's key** from a maintenance job, every 15 minutes: the user and its policy
  first, then the Secret `<id>-backup-s3`. Nothing restarts. The barman-cloud plugin (v0.15.1) reads the Secret for each
  command and holds it for ten seconds at most. The policy has the folders that the databases use now, so a prefix that was
  changed on the provider since does not matter, and the folder a database is being restored from, also when its source is
  deleted. A database that is wired to another endpoint or bucket than the provider's keeps its key, and the API's log names
  it (`backs up to another store`). A provider that is `DISABLED` is not visited.
- **What the key still shows:** RustFS treats a check of the bucket, which barman-cloud sends first, and a listing without
  a prefix as one request. So the names, sizes and times of all files in the bucket can be listed with it, not read. Names
  hold database ids, no names of customers.
- **Without `adminApiUrl`** every database has the provider's one key, which reaches the backups of all projects in the
  bucket. The provider's page says so (`configNotes`). RustFS: set the three keys. **Ceph RGW, AWS S3 and others:** the
  portal has no way to make limited keys there, and nothing changes in v0.19.1. Offer databases on such a store only to
  projects that may see each other's backups, and give the key no `s3:BypassGovernanceRetention`, so that locked backups
  cannot be deleted with it.
- **The old key stays valid until you change it.** On a site of the installer: `make upgrade`, then `make backup-key`
  ([install.md](install.md#the-key-of-the-backup-bucket)). On another RustFS: wait until no Secret has the old access key,
  half a minute more, and until no backup and no recovery (pods with the label `cnpg.io/jobRole=full-recovery`) runs that began before.
  With MariaDB or MySQL databases, check first that their binlog archiving uses the new key.
  Then give that user a new secret on the store and as `secret.backupSecretKey`.

  ```bash
  kubectl get secrets -A -l app.kubernetes.io/managed-by=proxcloud \
    -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name} {.data.ACCESS_KEY_ID}{"\n"}{end}' | grep " $(printf %s <old access key> | base64)$"
  ```

At create, every backup-capable engine (postgresql, mysql, mariadb, ferretdb) is wired to the
store with a weekly schedule (`0 2 * * 0`) and 30 days of retention (7 on the platform-managed
store, which accepts 1 to 30), because a WAL/binlog archive
without a base backup underneath it restores nothing. A new mariadb database gets a daily schedule (`0 2 * * *`) and 7 days
on every store: it ships no log, so what is written after a backup is in none ([limits](#limits-of-mariadb-backups)). ProxCloud writes a per-database Secret
`<id>-backup-s3` on the DB cluster (the values never carry credentials). `SET_BACKUP
{enabled?, schedule, retentionDays}` changes the schedule (a 5-field cron, `""` = on demand
only; the store stays wired so continuous archiving and point-in-time recovery keep working),
`CREATE_BACKUP` takes one now and `LIST_BACKUPS` reads the engine's backup objects live, newest first: `name`, `phase`,
`createdAt`, `startedAt`, `finishedAt` and `error`, the operator's own text on why a run failed (empty when it did
not fail). The console shows it under the run. For mariadb the list is the files in the store
([below](#the-backups-of-a-mariadb-database)). On postgresql, ferretdb and mysql, `CREATE_BACKUP` answers `409` while the
backup asked for last is not completed: for an hour when it never began, for a day when it does not end. On a database chart
before 0.8.1 each backup taken by hand, also the one before an upgrade or a change of the users, takes the one before it off
the list. Its files stay in the store until the retention removes them. On a chart before 0.8.2, a postgresql or ferretdb database that
loses its schedule (`schedule: ""`) loses its scheduled backups from the list in the same way: update its chart first (`bump-chart`).
From 0.8.2 its `ScheduledBackup` stays, suspended, and the list with it. A schedule that is set again takes its next backup at the next
time of the schedule, or at once when one has passed meanwhile.

**A database made before its platform had object storage** (postgresql, ferretdb, mariadb, mysql) is not wired
by enabling the store, and neither is a ferretdb, mariadb or mysql database made by `v0.16`, whose store took
PostgreSQL only: its owner turns backups on, in the console (the database's Backups tab, **Turn on backups**) or
with `SET_BACKUP {"enabled": true, "schedule": "0 2 * * 0", "retentionDays": 7}`. Until then
`CREATE_BACKUP`, and a `SET_BACKUP` without `enabled: true`, answer `409 backups are not turned on for
this database; …` and change nothing.

- **It restarts a postgresql or ferretdb database.** The barman-cloud sidecar joins every instance pod, so
  CloudNativePG replaces the pods: a database of one instance is down while it restarts, usually for about half a
  minute ([Planned restarts](#planned-restarts)). With replicas, the replicas
  restart first and then the primary in place, without a switchover: the database accepts no writes until
  the primary is back. Open connections are closed after 5 seconds with chart 0.6.1, which the next point brings, and usually after 180
  where the provider still has an older one or the database keeps its own. The console says which before the click. For mysql the
  Percona operator adds its backup sidecar to the pods; for mariadb the chart adds the backup objects and,
  with one instance, leaves the `MariaDB` object as it is. With several instances on chart 0.7.0 or later the database also gets
  [the limits of its binary logs and the repair of its replicas](#a-mariadb-database-from-chart-070), and restarts for it: the
  replicas first, the primary last. The console says for both engines that the database can restart.
- **A postgresql or ferretdb database takes the provider's chart in the same change**, if that is newer than its own:
  it restarts anyway, and only chart 0.6.1 and later have the short restart and the right first backup. From 0.6.4 it also
  gets the [limit of the log](#when-the-disk-is-full), with several instances. One with several instances on a chart before 0.5.1 keeps its chart: the newer one
  changes its image too, which CloudNativePG refuses together with the limit. mysql and
  mariadb keep their chart, because a newer one can restart them. An operator-configured store changes no chart:
  `bump-chart` first.
- **Recovery reaches back to the first completed backup**, not further. With a schedule, the first backup of a
  postgresql or ferretdb database starts by itself once the database is healthy again, and the history is empty until
  then (chart 0.6.1; the backup objects are in ArgoCD sync wave 1). On an older chart, and for mysql and mariadb, it can start
  before the restart and fail, and a failed run is not repeated before the next scheduled time, up to a week later:
  check `LIST_BACKUPS` for a completed run and take one with `CREATE_BACKUP` if there is none. Without a
  schedule, always take the first one with `CREATE_BACKUP`.
- The portal applies the project namespace again (its egress fence then admits the store), writes the
  project's own credentials into `<id>-backup-s3`, then changes the Application in one patch. If a step
  fails the database is as it was; send the same request again.
- A database that already has a backup block or another policy marker keeps its store: it is never moved.
- [What mysql and mariadb still lack](#what-mysql-and-mariadb-still-lack) holds for a database turned on later too.

| Engine | Mechanism |
|---|---|
| postgresql, ferretdb | CloudNativePG through the **barman-cloud plugin**: an `ObjectStore` CR per database, `isWALArchiver` on the Cluster, `ScheduledBackup` (6-field cron, converted by the chart) and `Backup` CRs. Needs CNPG plus `plugin-barman-cloud` (and cert-manager) on the DB cluster |
| mariadb | `PhysicalBackup` `<id>-b-<hash of schedule and store, from chart 0.7.0 also of the room for the copy>` (`onDemand` stamp; `<id>-backup` up to chart 0.6.3). With several instances, from chart 0.7.0, also `<id>-r-<hash>`: suspended, a template for [the copy of a replica](#a-mariadb-database-from-chart-070) |
| mysql | Percona `backup.storages` (xbcloud) with a weekly full and daily incrementals, plus `PerconaServerMySQLBackup` for on-demand. [None of it works yet](#what-mysql-and-mariadb-still-lack) |

Retention is a recovery window only for postgresql and ferretdb: barman keeps the older base backup the window still
needs. mariadb-operator deletes a backup once it is older than the retention, and the Percona operator keeps a number
of full backups. With the weekly schedule and 7 days, both hold little more than the newest full backup right after it
is taken. Choose a daily schedule or a longer retention for a mariadb or mysql database that must reach further back.

### When backup files leave the store

This is about the platform's own store. **The portal sets no rule on a store that an operator configured**; the end of this
section says what to do there.

Each project's bucket is versioned: a file that is deleted or written over stays in the store as an old version. That is a
safety net for a mistake, such as a tool or a person that deletes the wrong file. An operator can then fetch it back with the
store's root key; the portal, the backup tools and a restore never look at old versions. It is no protection against somebody who has
the project's own key, which may delete versions too. The tools delete without naming a version, and the project's key may not
set a rule. So until v0.18.0 nothing ever left the store: the retention took a backup off the list, and its data stayed for good.

- **Old versions now stay one to two days**: one day, rounded up to the next midnight UTC. It is the shortest time S3 knows, because
  every further day needs room for one more full copy of each MariaDB database. The store then removes them, usually within
  a few minutes, and the delete markers with them. The portal sets this as two lifecycle rules on every project's bucket,
  `proxcloud-old-versions` and `proxcloud-delete-markers`.
- **Two [maintenance jobs](jobs-scheduling.md#maintenance-jobs) do it**, each every 15 minutes and on one API replica at a time, and
  they need no job scheduler: `backupExpiry` sees to the rules of every bucket, a new one's too, and `databaseSweep` cleans up after deleted databases.
  While the store does not answer, the log says `expiry of deleted database backups`, and the next run tries again. With
  `PROXCLOUD_JOBS_MAINTENANCE_ENABLED=false` neither runs: no bucket gets a rule and no deleted database a day, until they are on again (the deletion of a whole project still
  sets it for its databases).
  The rules that are there go on, because the store follows them by itself.
- **What the update to v0.18.0 does to a site:** within about 15 minutes every existing bucket gets the rules, those of deleted projects
  too, with the job scheduler on or off, and the store removes the old versions that are past their day. The used space falls by all that the
  retention has deleted since the first backup. Every backup in the list, and the log that goes with it, stays: only files that were deleted already, or
  written again since, go, and no customer could restore those. If you want to keep one, copy it before the update. A site with many
  slow buckets needs some runs for all of them. A provider that is disabled gets nothing until it is on again.
- **A rule of your own stays, word for word**, also what RustFS knows beyond S3, whether you set it before the update or later. To keep old versions
  longer, change the days in `proxcloud-old-versions`, or disable it: from then on that one is yours too, and the portal only puts it back when it is gone.
  You can also add another enabled rule for old versions or for deleted files (`NoncurrentVersionExpiration`, `DelMarkerExpiration`). Of two rules the
  shorter one wins, so the portal then takes its own one-day rule away from the files that yours is for:
  - all files of the bucket: only your rule counts. One with `DelMarkerExpiration` alone ends deleted files; the old versions of files that were only written over stay;
  - a folder without database backups: in place of `proxcloud-old-versions` come `proxcloud-old-versions:pc-d-`, `:std-` and `:proxcloud/`, for the backups
    beside your folder, and the portal ends nothing else in the bucket;
  - a part of the backups, such as one database, a tag or a size: S3 has no filter for the rest. So the portal has no rule for that folder
    (`pc-d-`, `std-` or `proxcloud/`), and the old versions that your rule leaves out stay for good. The log says `keeps old versions of some backups only`
    at each run, with the bucket and the rule. Give your rule the whole folder, or set a second one for each other database.
- **Leave `proxcloud-old-versions` out of the set you write** when you add such a rule: every bucket has it soon after the update, and it still ends old versions after a day until
  the job has made room for yours, up to about 15 minutes later. With the maintenance jobs off nobody makes room. The next run puts back what is missing beside your rule, and all of it once your rule is gone.
- **Do not change the rules of a bucket while a job may do so**: S3 has no single step for reading and writing them, so the later of the two writes wins.
  Read them again a minute later.
- **The backups of a deleted database** cannot be restored any more
  ([MariaDB](#what-a-mariadb-restore-needs-of-its-source): some minutes more). When the sweep has cleaned up after
  the delete, it sets a day for the database's folder: after as many days as the database kept its backups, at midnight UTC
  (rule `proxcloud-deleted:<folder>`). When the marker does not say how many, for example after an Application that was lost, it is 30 days.
  Two days later the store has removed the data, or later when a rule of your own keeps old versions longer. So with 7 days of retention all of it is gone after about 9 to 10 days. The deletion of a project does the same for each of its databases. While the store is away or refuses the rule, the database's
  marker Secret stays, and the deletion of its project waits; a database that never had backups does not ask the store. The rule goes after its day, once
  no file is left in the folder. A run begins to look at such folders for half of its time, leaves the rest to a later one, and begins with others each time.
- **A bucket takes 1000 rules**, so about 1000 databases with backups can be deleted in one project within their retention. The next one waits:
  its marker Secret stays, the log names the bucket, and it gets its rule, with its days counted from then, when those of earlier ones are gone.
- **Before you put a deleted database back by hand** under its old id, remove its `proxcloud-deleted:` rule. It would
  delete its new backups as well.

**What stays until an operator removes it**, because the portal cannot know that nobody needs it:

- the files of a database that was deleted before v0.18.0, unless somebody
  [wrote the note of the delete](#a-deleted-database-that-goes-on-running) on its marker;
- those of a database whose Application was lost or removed by hand, not through the portal, with the same exception;
- those of a MariaDB database [whose volumes the portal had no right to delete](#the-volumes-of-a-deleted-mariadb-database), when its whole
  project was deleted meanwhile;
- the bucket of a deleted project, which is empty once its files are gone.

To remove them, use any S3 client with the internal store's root key, from an address in
[`adminSources`](managed-object-storage.md#what-an-operator-enables). The key is in the Secret `objectstore-internal-root` in the store's
namespace on the platform cluster:

```bash
export AWS_ACCESS_KEY_ID=<RUSTFS_ACCESS_KEY> AWS_SECRET_ACCESS_KEY=<RUSTFS_SECRET_KEY> AWS_DEFAULT_REGION=us-east-1
s3() { aws --endpoint-url https://s3.<site>:9444 "$@"; }
s3 s3 ls                                                          # one bucket for each project that ever had backups
s3 s3 ls s3://cnpg-backups-<projectId>/                           # <id>/ are postgresql and ferretdb databases
s3 s3 ls s3://cnpg-backups-<projectId>/proxcloud/                 # <id>/ are mariadb and mysql databases
kubectl get applications -n argocd -l app.kubernetes.io/managed-by=proxcloud,proxcloud.io/project=<projectId>   # the databases that are there
s3 s3 rm --recursive s3://cnpg-backups-<projectId>/<id>/          # an id that is not among them
s3 s3 rm --recursive s3://cnpg-backups-<projectId>/proxcloud/<id>/
s3 s3 rm --recursive s3://cnpg-backups-<projectId>/proxcloud/<id>-binlog/   # if the list has it
```

The space is free one to two days later, or when a rule of your own for old versions says so. **Check the id twice**: this is also the folder of a database that is only broken.

**On a store of your own** the retention works as before, and nothing more is done. If its bucket is versioned, set such a rule
yourself. The installer makes the bucket `cnpg-backups` on its RustFS versioned, with an Object Lock of 30 days, and sets a rule only for
the folder `portal/` of the [portal database's backups](portal-database-backup.md#the-installers-bucket), so
other deleted backups stay there. With this rule they go once they were deleted for a day and their lock has ended:

```bash
aws --endpoint-url https://<your store> s3api put-bucket-lifecycle-configuration --bucket cnpg-backups --lifecycle-configuration \
  '{"Rules":[{"ID":"old-versions","Status":"Enabled","Filter":{"Prefix":""},"Expiration":{"ExpiredObjectDeleteMarker":true},"NoncurrentVersionExpiration":{"NoncurrentDays":1}}]}'
```

The command replaces all rules of the bucket: read the ones it has first (`get-bucket-lifecycle-configuration`).

### The backups of a MariaDB database

mariadb-operator keeps one object for a schedule and none for a run, so ProxCloud reads the backups from the store
(from v0.18.0). The portal lists the database's folder, on the platform's own store at its admin address with the store's
root key, on an operator-configured store at `config.database.backup.endpoint` with the provider's keys. **An
operator-configured store must therefore be reachable from the portal too**, not only from the database cluster. After the
provider was given another store, a database that still has the first one is listed there, with the keys in its own
`<id>-backup-s3`.

- **`LIST_BACKUPS`** answers one entry for each file: `name` (`physicalbackup-<UTC time>.xb.gz`), `phase` `completed`,
  `createdAt` and `startedAt` (when the run started, from the name), `finishedAt` (when the file was complete) and
  `sizeBytes`. While the last run left no file it comes first, with the phase `running`, `pending` (its pod waits for a
  machine with room, `error` says for what) or `failed` (`error` is what the pod said, empty once the pod is gone).
  A file has `restorable: false` when no create here would take it: the provider's store or folder is not the one the
  database has any more, or the source's `root` password is gone. `CREATE_BACKUP` answers `requestedAt`; the run it asks for
  has a `createdAt` that is not before that, a run that was on its way has an earlier one.
  `Failed` on the `PhysicalBackup` object does not mean the last run: it stays while one of the last five failed jobs is
  kept. A run is tried up to six times, and between two tries it can show as `failed`.
- **The row of the database** has `last_backup`: `{phase, started_at, completed_at, error}`. `phase` is `completed`,
  `running`, `pending`, `failed`, `none` (nothing ran and there is no file) or `unknown` (the store or the cluster does not
  answer); `completed_at` is when the run of the newest file started. The customer's console shows from it the last good
  backup and its age, in red when the last run failed, and as overdue when it is older than two days with a schedule for
  every day. A restored database has
  `restored_from: {id, backup_at}`; `backup_at` is missing on one made before v0.18.0, where only the time that was asked
  for is known.
- **A store that does not answer** is `503` for the list and for a restore, never an empty list. The list and the restore
  wait 10 seconds for it. The page of databases waits 3 seconds, once a minute, and shows `unknown`.
- **Another schedule needs chart 0.6.4.** The operator's webhook refuses to change the schedule or the store of an
  existing backup object. Up to chart 0.6.3 there is one object for good (`<id>-backup`), and a changed schedule leaves the
  Application out of sync: the database serves but shows `PROGRESSING`, and `SET_PARAMETERS` answers `409` to other
  parameters than the ones applied last.
  `SET_BACKUP` now answers `409` there, changes nothing, and names the schedule that the cluster has. The retention, a run
  by hand and going back to that schedule are taken, and so is turning backups on for a database that never had them.
  After the provider was given another store, `SET_BACKUP` is refused altogether on a database that has them, which keeps the store and the keys it has: do not take the old store away before
  such a database is on 0.6.4 and its backup settings were saved once more. **From then on the portal lists only the new
  store**: the backups in the old one leave the list and cannot be restored from the portal, and nothing expires them any
  more. Chart 0.6.4 names the object after its schedule and its store. A changed schedule is a new object, which **takes one full backup at once**, and a run of the old one that
  is not over is stopped. The files stay: same folder, same retention.
- **A database on which such a change was refused already** gets free either way: `SET_BACKUP` with the schedule that the
  `409` names, or `bump-chart` to 0.6.4 ([chart pin](#chart-pin--platform-update)), which then applies the new schedule.
- **`bump-chart` to 0.6.4 or to 0.7.0 takes one full backup of each MariaDB database it moves**, and stops a backup that
  runs. With many databases move them one by one, not all at once. From 0.7.0 the room for the copy
  (`mariadbStagingGi`) is in the name too: after a change of it the next change of the backups, or the next chart, makes a
  new object, which takes one full backup.

**Restore always produces a NEW database** (the physical backups only lay down on a fresh data
directory, the source keeps running):

```json
POST /api/v1/project/{projectId}/cloud
{"type": "DATABASE_CLUSTER", "data": {
  "name": "orders-recovered", "engine": "postgresql", "version": "17",
  "replicas": 1, "cpu": 2, "memoryGiB": 4, "storageGiB": 20,
  "restoreFrom": {"sourceDatabaseId": "pc-d-1a2b3c4d", "targetTime": "2026-11-01T09:30:00Z"}}}
```

`sourceDatabaseId` must be a database of the same project, engine and version with backups enabled;
`targetTime` (RFC3339) is optional. What an engine makes of it, and what else it asks for:

| Engine | Restore |
|---|---|
| postgresql | The same major version, also one that is out of support, on the Debian release of the source; to a time before the source's system image was updated, on the old one. Recovers to `targetTime`; omitted, replays the archive to its end |
| ferretdb | The same version, because it names a matched pair of frontend and DocumentDB images. Recovers to `targetTime`; omitted, replays the archive to its end |
| mariadb | The same version. Restores one file: the one that `backupName` names, else the newest one that started at or before `targetTime`, else the newest one. Not both fields; a field that is not text, or only blanks, is `400`. A backup of one instance goes into one only, a backup of several into any number the location offers. The source must still exist, or be just deleted ([why](#what-a-mariadb-restore-needs-of-its-source)). Changes made after that backup are not replayed, also for a replicated database |
| mysql | [Does not work](#what-mysql-and-mariadb-still-lack). The portal takes the same version and `backupName`: a `PerconaServerMySQLBackup` of the source that succeeded, from `LIST_BACKUPS` (scheduled runs are named `cron-<databaseId>-…`). `targetTime` answers `400` |

A restored postgresql database takes the `max_connections` that the source has when the restore is requested, but at
least 100, PostgreSQL's default. The other settings start at their defaults. `SET_PARAMETERS` replaces the whole set,
so when you set them again, include `max_connections`: left out, it returns to the default of 100. Wait until the new
database is ready before you change its settings. Until then `SET_PARAMETERS` can answer `409` and offer only `{}`: do
not send it, it removes `max_connections` and the restore can pause. A smaller restored database gets the value too,
and the portal checks only that it is from 10 to 5000, whatever the size: give the new database enough memory for it.

PostgreSQL's recovery pauses for good, and the new database stays in progress, when the archive says that the source
allowed more connections than the new database does. **Three cases still do that**:

- `max_connections` of the source is raised while the restore runs. Do not raise it until the new database is ready. If
  it was raised and the restore is paused, delete the new database and restore again.
- It was raised and then lowered or cleared again after the base backup that the restore starts from. Delete the new
  database, set `max_connections` of the source to the highest value it had since that backup, sending the source's other
  settings with it because `SET_PARAMETERS` replaces the whole set. Wait until that is applied (the source restarts) and
  restore again, with the same `targetTime` if you had one. Or take a new backup of the source
  with `CREATE_BACKUP`, wait until it is completed and restore without a `targetTime`: this recovers only the latest
  state. If the source can do neither, restore to a `targetTime` before the last transaction that the source committed
  before the raise. Everything committed after `targetTime` is missing from the new database. A time between that
  transaction and the raise does not work: recovery reads on to the raise and pauses.
- The base backup was taken while the source was below 100, and `max_connections` was cleared since. The source then has
  no value to take, and recovery runs with the lower one of the backup. Delete the new database, set `max_connections`
  of the source to 100, together with its other settings, wait until that is applied and restore again.

Select the source database's **service and region**, whatever the engine.
The source ID must identify one database in the project. A duplicate ID across locations is ambiguous.
Before creating anything, the portal also reads the source Application on that service. Its chart values must
be synced and point to the configured backup store; the database itself can be degraded. A conflict (`409`)
means the source could not be confirmed. Refresh the database and check its backup settings. If the cluster
cannot be read (`503`), wait until it is available. Neither check verifies that a base backup and enough WAL
exist to reach the requested time. PostgreSQL recovery uses the archive and optional time, not a named backup.

For mariadb the portal reads the store instead, before anything is created, and gives the operator the time of the very
file it found, whose name it keeps in `restore.backupName`. A change of the source that is not applied yet, such as another schedule, is not in the way; a version
upgrade that is not applied yet is. No file at or before the time, or a named file that expired, answers `409` and says
which files there are; a store that does not answer is `503`, and nothing is created. Before, such a restore made a new
database that waited for ever.

The operator can be told a time, not a file, and each instance of the new database reads the store by itself. A file that
leaves the store before the last one has read it is therefore lost to the restore. When it expired, normally every older
file did so before it, and the operator waits for ever; when an older one is still there (a file deleted by hand, or an
expiry that failed on the older one), the operator takes that one.
The new database's `status_message` names the lost file while it is being filled. Before you restore a file that is about
to expire, set a longer retention on its source, where the store takes one ([limits](#limits-of-mariadb-backups)).

### What a MariaDB restore needs of its source

A backup is a copy of the source's data directory, so the new database has the accounts of the source. The customer's console offers
the restore next to each backup, and in the form for a new database where MariaDB is on sale. There a file has to be chosen, and
`backupName` names it; a `targetTime` goes through the API only. The form offers no more instances than the file can start and the
location has machines for, says why, and reads the file's limit again right before the create. A source that was just deleted is not in the form.

- **The source's `root` password.** The operator signs in with it, and the server restarts for ever with another one. The
  portal copies it from the source's `<id>-root` secret into the new database's before it creates anything. That secret goes with its
  database: **count on a restore only while the database it was taken from exists.** After a delete it still works through the API until
  the periodic sweep has removed the secret, which is a matter of minutes, because the marker keeps the database's settings that long.
  From then on the answer is `409`, and nothing is created. A source that is deleted once the create has answered is not in the way.
- **As many instances as its backups can start.** A database with one instance writes no binary log, so its backup has no
  position from which the operator could start replicas: such a copy got the rows and never became ready. A restore of it into more
  than one instance is `400`, and `LIST_BACKUPS` says `restoreMaxReplicas: 1` at the file. **So a restore makes no copy with three
  instances of a database with one**, and the console offers none. A file does not say how many instances there
  were. A database made since v0.18.0 keeps the number it was made with, which its Application notes (`proxcloud.io/instances-at-create`).
- **A database from before v0.18.0 may have been scaled**, so the portal goes by the syncs that ArgoCD remembers, the last ten that
  succeeded. A file goes into several instances only when the last sync before it and the next one after it both had several; without a next
  one, what is asked for now counts. One instance only is for a file from before all of these syncs, from within an hour of a change to or from one
  instance, and from between a sync with several instances and one with a single instance: a sync that failed is not remembered, but
  it may have scaled the database all the same. **What the portal cannot see:** a database that was scaled to one instance and back,
  when the sync to one instance failed, also if the later one succeeded. Restore a file from that time into one instance, whatever the list says.
- `app` gets a password of its own. **The other users of the source come along with the passwords they had**, also those that
  were deleted after the backup. `MANAGE_ACCESS` of the new database does not list them. In a restored PostgreSQL database the console
  shows them as [users that can still sign in](#a-removed-postgresql-user).

A copy that the API made before v0.18.0 without the source's password never started, and the upgrade does not repair it. A copy that runs,
because somebody copied the password by hand, is fine: leave it alone. Before you delete one that does not run, check that its source is
there and the backup is still listed, restore again, and look at the rows of the new one. If the source or the backup is gone, do not
delete the copy: the portal would remove its volumes too, and they can hold the only data that is left. An operator can try to
put the source's password into the copy's secrets, if it is still known, and restart its pod. `<id>-root` alone should not be enough: `internal-<id>` is
the operator's own copy of the password, which follows only while the database is ready. This was not tried on a cluster.

### Limits of MariaDB backups

Every backup of a MariaDB database is a full copy of it. On the platform-managed store these copies share the room with the
log archive of every PostgreSQL database, and a full store stops that archive. So on this store:

| What | Limit | Otherwise |
|---|---|---|
| Schedule | One fixed minute and one fixed hour, on the days you want: at most one run a day. The schedule a database has already is taken again, whatever it is | `400` |
| Retention | 1 to 7 days | `400` |
| `CREATE_BACKUP` | Not while the store holds three backups that began in the last 24 hours, whatever started them, and not while the one asked for last has no file yet (after an hour it counts as failed) | `409`, with the time from which on to try again |
| The store does not answer, or has no bucket for the project | No backup is started | `503` |

These refusals carry `errors.details.reason` = `mariadb_backup`. **Room to plan** for the sum of the data of all MariaDB
databases, before compression: 9 times with the daily schedule and 7 days, 27 times if each database gets three backups a
day. That is every backup of the last nine days: the seven of the retention, and up to two until
[the store has removed](#when-backup-files-leave-the-store) a deleted one. A deleted database counts until its files are gone.
A lifecycle rule of your own that keeps old versions longer needs a full copy more for each day.
It is a figure to plan with, not a hard bound: a run by hand that takes longer than an hour does not hold the next one,
each changed schedule takes one backup at once, also while three are there, and a database with a more frequent schedule from
before the limit keeps it until somebody changes it. An operator-configured store has none of these limits. A database that
kept more than 7 days before the limit goes on; its next `SET_BACKUP` has to name 7 or less.

### What mysql and mariadb still lack

The policy, the project's bucket, the limited user and its S3 permissions are in place for both. The gaps of mysql were
seen on [a local cluster](#what-was-tried-of-the-other-engines); **do not offer mysql while they are open.** The one of mariadb
was found in the operator's source and the chart, and matters only for a recovery to an exact time.

- **mysql backups, on any store, before chart 0.8.0:** the Percona backup Job calls the database pod on port 6450. Its pod
  carries the backup's name in `app.kubernetes.io/instance`, not the database id, so the namespace's default deny and the
  chart's NetworkPolicy block the call. The backup fails. Chart 0.8.0 puts the label `proxcloud.io/backup-of: <database id>` on
  the Job and admits it to that port. Read in the source of operator 1.3.1 and rendered, not run on a cluster yet.
- **mysql on the platform-managed store:** the Percona operator talks to the store from its own namespace, which the store's
  ingress fence does not admit. A backup then has no state at all, and the list shows `UNKNOWN` without an error. No restore
  starts either.
- **mysql backups once both work:** with the weekly schedule a new database has none until the first Sunday,
  because the daily incrementals fail without a full one. Before chart 0.8.1 each `CREATE_BACKUP` takes the one before it off
  the list. The files of a backup taken by hand stay in the store: nothing expires them.
- **mysql restores once both work:** the operator looks in the new database's own empty folder, so the new database
  is `READY` and empty, and nothing in the portal says that the restore failed. With the right folder it never becomes
  ready, because the backup has the passwords of its source.
- **mariadb binlogs:** nothing archives them, so a restore lands on a backup. mariadb-operator does it only from a database
  with `spec.pointInTimeRecoveryRef`, which no chart sets; the `PointInTimeRecovery` that the chart renders for several
  instances with backups archives nothing. A replay also makes the operator read the archive's index from its own namespace, which the same fence blocks.

## Pricing (DigitalOcean parity)

The seed price plan carries **one `database_cluster` rule per engine** (filter `engine eq …`),
rated on the pre-multiplied totals and derived from DigitalOcean's managed-databases price
list (monthly/730h; derivation table in `deploy/seed/price-plan-seed.json` `_readme`):

| Engine | vCPU/h | GB-RAM/h | GB-disk/h | DO anchor |
|---|---|---|---|---|
| postgresql, mysql, mariadb, ferretdb | $0.002740 | $0.015068 | $0.000295 | $15.15/mo (1c/1GB/10GB), exact at small tiers |
| valkey | $0.002945 | $0.014658 | $0.000295 | $15/mo (1c/1GB/10GB) |
| opensearch | $0.002740 | $0.006164 | $0.000295 | exact on all three DO tiers |
| kafka | — | $0.028767 | $0.000295 | DO prices the 3-broker cluster; RAM-rated |

Example: a PostgreSQL 2 vCPU / 4 GB / 60 GB single node rates to $60.90/mo (DO: $60.90);
Kafka with three 2c/2GB brokers at 40 GB each rates to about $149/mo (DO: $148.80).
Re-derive when DO reprices.

## HA and write-node failover (why the endpoint never moves)

The customer-facing address is the LB Service address. Failover never changes it; the "flip to
the new write node" happens INSIDE the cluster, behind the LB:

| Engine | Write-path routing behind the LB |
|---|---|
| postgresql | LB Service selects `cnpg.io/instanceRole: primary`; CNPG re-labels pods on failover/switchover, so the Service endpoints flip to the new primary |
| mysql | the LB Service selects the operator's HAProxy pods (`component=proxy` + this database's `app.kubernetes.io/instance`); the proxies route writes to the GR primary, so the address holds across a failover. A database made before chart 0.8.0 still selects the old `component=haproxy` and refuses every connection until `bump-chart` |
| mariadb | LB targets the chart-owned HAProxy, whose backend is the operator's `<id>-primary` Service — the operator re-points its endpoints on switchover/failover |
| ferretdb | LB targets the stateless frontends, which talk to the CNPG `-pg-rw` Service (operator-managed) |
| valkey | beta: the LB targets every instance, and a replica refuses writes with an address inside the cluster. One instance only |
| opensearch | LB targets all nodes (every node coordinates); cluster re-elects internally |
| kafka | Strimzi-created LBs: ONE bootstrap address + one per broker (advertised addresses), so N+1 LoadBalancer Services per cluster; partition leadership moves internally |

Clients reconnect to the SAME host:port and land on the new primary. No DNS TTL. In a planned restart nobody can write
for some seconds ([Planned restarts](#planned-restarts)). When the machine of a postgresql primary is lost it is longer:
44 to 75 seconds in the test below and up to 87 in an earlier series, on a cluster that calls a machine lost after 16
seconds. Kubernetes' own default is 50 seconds, so count on about a minute and a half, sometimes more. This holds while
the CloudNativePG operator runs. When it is lost with the same node it takes
[longer](#when-the-cloudnativepg-operator-is-lost-too): about half a minute more on a platform of release 0.18.0 or newer, and six
minutes or more in all on an older one. This is added up from Kubernetes' waits, not measured.

### What a failover can lose

A failover happens when the primary fails without a clean stop, for example with its machine. A planned restart, a new
size or an update of a postgresql or ferretdb database loses nothing that was confirmed: the old primary first hands
everything to the replicas.

| Engine | Instances | Confirmed writes a failover can lose |
|---|---|---|
| postgresql, ferretdb | 1 | none: there is no failover. The database is away until its instance runs again on its volume |
| postgresql, ferretdb | 2 | the last ones: a write is confirmed before the replica has it |
| postgresql, ferretdb, chart before 0.6.2 | 3 | the last ones, as with 2 |
| postgresql, ferretdb, chart 0.6.2 or later | 3 | none when one machine fails while both replicas follow; the exceptions are below |
| mysql | 3 | none when one machine fails: the group's majority has a write before it is confirmed. Seen only on a repaired copy of the chart: [do not offer it](#what-was-tried-of-the-other-engines) |
| mariadb | 2 or more | none while a replica answers. After 10 seconds without an answer the primary confirms alone, and such writes are lost when a replica that lacks them takes over. From chart 0.7.2 on the primary has a write in its log on the disk before it confirms; before, a power cut could take confirmed writes and leave [replicas that lack rows](#a-mariadb-whose-replicas-lack-rows) |
| valkey | 1 | the writes since the last snapshot, when its process dies |
| valkey | 2 or more | nothing takes over: nobody can write until the primary is back. When only its process died, 24 of 117 confirmed writes were lost in one run |
| opensearch | 3 | none for an index with a replica shard, which is OpenSearch's default. An index without one is away with its node |
| kafka | 3 | none for a producer with `acks=all` on a topic with the chart's defaults (three copies, `min.insync.replicas` 2): two brokers have the record. The last ones with `acks=1`, or on a topic that was made with less, or while the database had one broker, or after a try to go back to one: the three brokers stay, and new topics get one copy |

The table is about the data. A ferretdb database is reached through its frontend, one pod with any number of instances:
when its machine is lost, clients cannot connect until the pod runs on another one, also when no write is lost. Kubernetes waits 50 seconds
until it calls the machine lost, and then 30 more from chart 0.7.3 on, and 300 on an older chart. This is added up, not measured.

The postgresql rows with two and three instances are measured (below). ferretdb has the same setting on the same kind of
`Cluster`; with three instances none was lost in [the test](#what-was-tried-of-the-other-engines), which has the rows of the
engines after mariadb too. The mariadb row is read in the documentation of MariaDB and its operator and in the chart.

**Three instances of postgresql or ferretdb** (`spec.postgresql.synchronous` on the CloudNativePG `Cluster`: `any`, `1`,
`preferred`). A write is confirmed once one of the two replicas has it on disk. What that means:

- **Every write waits for a replica.** With one client that writes without a pause, the median write took 4.2 to 7.8 ms
  instead of 2.0 to 4.1 ms (three runs each). All instances were on one computer: a real network adds its round trip.
- **Writes go on without a replica**, after a pause, while the CloudNativePG operator runs
  ([without it](#when-the-cloudnativepg-operator-is-lost-too) they wait). With the machine of one replica lost there was no pause. With both
  lost at once nobody could write for 78 seconds (machines called lost after 16 seconds), then the primary confirmed
  alone. What it confirms alone can be lost, also for some seconds after a replica is back.
- **"Ready" is not "follows the primary".** CloudNativePG waits for every replica that is Ready, also for one that is up
  and cannot follow. While the other replica answers, nothing is noticed. If that one goes too, **every write waits until
  one of them follows again**. In a test nobody could write for 88 seconds, until the machine of the other replica was
  started again. The database's page names such an instance when its log says why
  ([below](#an-instance-that-does-not-follow-its-primary)). The operator sees every one: it is missing in
  `select application_name, state from pg_stat_replication` on the primary.
- **Two instances that stop together are not covered**: the primary and the replica that had the write on one machine
  ([small sites](#several-instances-on-a-small-site)), or one failure right after the other. The third takes over with
  what it has.
- **A client can opt out**: `SET synchronous_commit = local`, also on its role or database, confirms before a replica has
  the write. It is no parameter of the console, and CloudNativePG refuses `synchronous_standby_names` as one.
- **An existing database** takes it with `bump-chart` to 0.6.2, one that is scaled from one or two to three instances
  with the scaling, when its chart is 0.6.2. CloudNativePG reloads the configuration: nothing restarts, and no write
  failed in the test (longest wait 0.7 seconds).

**Why not with two instances.** The one replica is then the only one that can confirm. In a test it was up but could not
follow: every write waited for the 128 seconds until it was repaired by hand, and would have waited longer. With the old
setting writes went on. An old primary that cannot follow after a failover is that state (#1200), so the failover itself
could stop the database. Losing the machine of the replica also stopped writes, for 17 seconds, where three instances did
not notice. Offer three instances where confirmed writes matter.

**Why `failoverQuorum` is off.** With it CloudNativePG fails over only when it can prove that a replica has every confirmed
write. In the test of a double failure (the replica away for a while, then the primary's machine lost and the stale
replica back) it held the failover back, and nothing was lost; without it the stale replica took over and all writes of
the time it was away were gone, 10,332 of 21,975 in the test. That was a cluster of two instances with the setting of
three; with three the other replica must be gone too. But "held back" has no end when the old primary does not
come back: somebody must then promote an instance by hand (`kubectl cnpg promote`), and the console neither shows the
state nor can do that. It also refuses a failover when the primary and one replica stop together. CloudNativePG 1.30
still calls it experimental in its documentation.

**The measurement** (2026-12-23, CloudNativePG 1.30.2 and PostgreSQL 18.7, a kind cluster in a virtual machine on a busy
computer). The CloudNativePG operator ran on the control plane node, which no test stopped. Five clusters with several
clients that write all the time. In each of seven rounds the node with the primaries lost its network and their processes
were killed; in two of the rounds the whole node was killed. Then every confirmed write was looked for on the new
primary:

| Instances and setting | Kills that lost writes | Writes lost | Nobody could write, median |
|---|---|---|---|
| 3, before chart 0.6.2 | 1 of 7 | 4 | 47 s |
| 3, chart 0.6.2 | 0 of 7 | 0 | 50 s |
| 3, chart 0.6.2 with `failoverQuorum` | 0 of 7 | 0 | 51 s |
| 2 (as the chart has it) | 3 of 7 | 9 | 45 s |
| 2, with the setting of three | 0 of 6 | 0 | 45 s |

The last row counts six kills: after the one of round 5 the check could not connect, and a later one found nothing lost. Every old
primary followed again after its node was back. In an earlier series of 35 kills two old primaries, both of a cluster of
two instances, could not follow again and had to be rebuilt. There two instances lost 1 write in one kill with their own
setting, and 3 in one kill with the setting of three, because the replica was just back and not waited for yet. Three
instances lost nothing in that series, with either setting.

### An instance that does not follow its primary

After a hard power loss the history of an instance can have gone another way than the new primary's. It then never
follows again, and CloudNativePG leaves it as it is. For postgresql and ferretdb databases with several instances the
database's row names such an instance in `database.stuck_instances`, and the database's page shows it. Each entry has:

- `name`;
- `since`: when its pod was last Ready. For a pod that is Ready on the timeline of an earlier primary it is the time of
  the last failover;
- `reason`, read from the last 200 lines of its log. A line counts when it is less than six minutes old: PostgreSQL
  repeats it;
- `rebuild`: whether a rebuild is offered. It is when the log says that the histories differ or that the primary no
  longer has the changes the instance missed.

An instance is named after five minutes. Without a reason in the log it is named after 15, with no rebuild on offer: it
may still be replaying. The key is absent when there is nothing to name, while the primary changes, and while the disk is
full. An instance that is Ready on the primary's timeline is named too, at once, when its log says that the primary dropped the
changes it needs, which happens with the [limit of the log](#when-the-disk-is-full) or when its replication slot is gone;
`since` is then the oldest such line of those 200, so it can be later than the real start. For this the sync reads the end
of the log of every replica. Where the log has no limit, as without backups, `reason` also says that the disk can fill, and
to rebuild the instance or grow the storage.

`REBUILD_INSTANCE {instance}`, **Rebuild** on the page, deletes the volume and the pod of that one instance, as
`kubectl cnpg destroy` does. CloudNativePG then makes a new one under a new name, as a copy of the primary. It reads the
cluster first and answers `409`, with nothing deleted, for the primary, for an instance that nothing says cannot follow,
while the primary changes, and while the primary is not Ready: the instance could then hold the last good copy. The
other instances are not touched. If another instance does not report its state either, CloudNativePG can wait with the
new one until that one is repaired or rebuilt too.

**When a machine has just failed, wait a minute before a rebuild.** Kubernetes takes about 40 seconds to notice that a
machine is gone, and until then a primary on it still counts as Ready.

The provider's credential needs `delete` on pods and `get` and `delete` on volume claims for it. A managed-services
platform gets them with platform chart 0.1.6. On a database cluster you run yourself, apply
[rbac.yaml](../deploy/dbaas-cluster/rbac.yaml) again. Until then the action answers `409` and says so.
None of this has run on a lab.

### How full the disk is

The row of a postgresql, ferretdb or mariadb database has `database.disk` from v0.18.0 (See #1338). A PostgreSQL whose
tables cannot grow goes on running: reads work, writes that need room fail, and CloudNativePG calls the cluster healthy.
So `READY` alone says nothing about it, and `disk_full` ([below](#when-the-disk-is-full)) comes only when it has stopped.

| `disk.state` | When | On the page |
|---|---|---|
| `ok` | Every instance the database has now was measured, and none is at the border | "Disk in use" with the percent of each instance |
| `almost_full` | An instance is at 85 % or more. It ends under 82 %, so a database at the border does not come and go. A write that failed for lack of room in the last 15 minutes is named, when there is room for smaller ones now | The warning with **Grow storage** |
| `full` | Writes fail: see below | The message with **Grow storage** |
| `unknown` | An instance could not be measured, and nothing above is known | "Not known". Never "fine", never "full" |

`full` needs one of these, and `message` says which:

- The database has stopped for it. Then `disk_full` and `status_message` on the row say it, and `disk` has no message of its own.
- The primary has not one page (8 KiB) left.
- PostgreSQL logged in the last 15 minutes that a write found no room (SQLSTATE `53100`), and the primary has less than 16 MiB,
  one log file, left, or its disk is not measured. In the second case the message says that how much is free now is not known.
- It was `full`, and less than 64 MiB are free since: a checkpoint gives a little back, and the next writes take it.

More about the states:

- **Another instance without room is `almost_full`**: writes go to the primary. The same holds while the primary role moves.
- **The percent is what a database can still write**, as `df` shows it: a reserve of the file system counts as used.
- **For 10 minutes after the storage grew it is `ok` or `unknown`**, never `almost_full` or `full`. What is measured, and what writes
  fail on, can still be the old volume, and storage that was grown twice cannot be made smaller again. A write that failed before
  these minutes are over does not count later either. A database that has stopped still says so with `disk_full`.
- **A reading is of one storage size and one number of instances.** When the row has others, or the reading is older than 20
  minutes, every answer of the API says `unknown`, also when the database cluster cannot be read.
- **The operator** sees `disk.message` and the use of each instance under **Clients → Cloud resources**, in the list and on the
  resource's page.
- **An open page** with a database of these engines reads the rows again every five minutes, also before the first reading of a new one.

**Where the figures come from.** The job `databaseDisks` reads them every five minutes, beside the services sync and not in it:

| Site | Source | What you do |
|---|---|---|
| A managed-services platform | The kubelets of the `dbaas` machines (`stats/summary`), through the platform cluster's API, with the admin credential that the portal runs the platform with. Also when the provider has a Prometheus | Nothing. No new right, no new component, no database restarts |
| A database cluster you run, with a Prometheus on the provider (`config.metrics`) | `kubelet_volume_stats_used_bytes` and `kubelet_volume_stats_available_bytes`, as disk autoscale | Nothing, when disk autoscale works |
| Any other | Only the log of the primary of a postgresql or ferretdb database, so a write that failed is said, and nothing before it | Set the provider's metrics source to Prometheus ([prerequisites](../deploy/dbaas-cluster/README.md)) |

The volumes are read once per provider and run, in at most 20 seconds; a machine that does not answer within 8 leaves only
its own instances `unknown`, and so does a kubelet's figure that is older than 10 minutes. The job lists the `Cluster` and
`MariaDB` objects of each project once: they say which instances there are, and which one takes the writes. Without them the
state is `unknown`. Only for a database that is nearly full or not known does it read the last 200 log lines of a PostgreSQL
primary, each in at most 5 seconds. All reads for one provider end after a minute.

- **It is no alarm by itself**: nothing is mailed, and a disk can fill within the five minutes.
- **A write that failed is known from the log for 15 minutes.** Where nothing measures the disk, a full one is `unknown` again
  when nobody writes for that long. A sort that ran out of room does not count: it gives the room back. A database user can raise
  the error by hand, and changes only what is said of that database.
- **mariadb** is measured the same way, and its log is not read. On a full disk a write can also wait instead of failing.
- **mysql, valkey, opensearch and kafka** have no `disk` on their row.

### When a volume stays smaller than the billed size

Every five minutes `databaseDisks` checks all engines, including MySQL. It compares `database.storage_gib`, the stored
size per instance, with the smallest bound data volume. It reads `status.capacity.storage` from each claim, not the
requested size or the space left on the file system. The provider needs `get` on volume claims. No metrics service is needed.

If the shortfall lasts at least ten minutes, **Databases** flags the row even if it is `READY`. Open it to see both sizes.
The customer and operator APIs include `database.storage_shortfall` with `actual_gib` (the smallest volume),
`missing_gib` (the total shortfall against the stored size, summed over undersized volumes), `since` (the first
observation in this run of readings) and `message`. This is separate from `disk` and `disk_full`.
If any claim cannot be identified or read, the warning disappears and the ten minutes start over on the next complete reading.
A reading older than 20 minutes or for a different size or instance count shows no warning.

Under **Clients → Cloud resources**, choose **Storage shortfalls** to see the affected databases and their total
missing capacity across projects.
Check the claim events, the storage class, quota and free space on Proxmox. **Billing still uses the stored size for every
instance.** Review the charges against each volume and the dates of the resize and recovery. For example, with 40 GiB
stored and volumes of 40, 20 and 40 GiB, billing counts 120 GiB and the list shows 20 GiB missing. Larger volumes do
not offset smaller ones. The list shows current shortfalls only; a successful expansion clears the warning but does
not correct earlier charges.

### When the disk is full

This is about postgresql and ferretdb. PostgreSQL stops when it has no room for its next log file. CloudNativePG then
waits (`Not enough disk space`), fails over to no other instance, and enlarges no volume.

- **The row says it**: `database.disk_full: true`, and `status_message` "The disk is full. Grow the storage, and the
  database goes on by itself, usually within a few minutes." The customer's page shows it with the button **Grow
  storage**. The operator sees the sentence under **Clients → Cloud resources**, in the list and on the resource's page.
- **`RESIZE_STORAGE` enlarges the volume claim of every instance**, which it leaves to CloudNativePG at any other time.
  First it asks the cluster for each claim, as a dry run. When one is refused the action answers `409` with the reason and
  nothing changes: the storage class does not allow expansion, or the provider's credential may not patch claims. It
  answers `409` too while the claims of the instances cannot all be read. Then the size is stored, and only then
  the claims grow. So no volume is larger than the size that is stored and billed, also when two API replicas grow the
  database at once or the caller goes away, and a claim never gets smaller.
- **It can be repeated.** While the disk is full the size the database has already is taken too, and enlarges the claims
  that are still smaller. A growth by a release before v0.18.0 leaves such claims, and so does one that the cluster refused
  halfway, for example at a quota: that answers `409` and says that the size is stored. Once the database runs,
  CloudNativePG enlarges such claims itself. When there are none the answer is `409`: choose a larger size, or wait.
- **[Autoscale](#vertical-autoscale-opt-in-surcharge-priced)** does the same when its disk leg is on. It stores no size that the
  cluster refuses, and no larger one before the volumes have the one before. When the size or the ceiling changes while it
  works, it stores nothing, and the next run looks again.
- **The right it needs:** `patch` on volume claims. A managed-services platform gets it with platform chart 0.1.7. On a
  database cluster you run yourself, apply [rbac.yaml](../deploy/dbaas-cluster/rbac.yaml) again.

**With backups, the log kept for an instance that does not follow has a limit.** The primary keeps its log for every other
instance until that one has read it, before v0.18.0 without a limit, until its disk was full. Now `max_slot_wal_keep_size` is a
quarter of the disk, and 512 MB at least, which CloudNativePG keeps anyway: 5 GiB of a disk of 20. It applies with several
instances and backups only. **It is no hard bound on the disk.** PostgreSQL drops the log at a checkpoint, so until the next one there
is more, usually up to `max_wal_size` (1 GB unless set), which PostgreSQL aims at and can exceed under heavy writes. A disk
of 1 or 2 GiB can still fill that way.

- **Without backups there is no limit, on purpose.** Nothing else has the log then: an instance that lost its place could
  not catch up, would stay Ready with old data, and a failover to it could lose every write since. So one that does not
  follow can fill the disk. The page names it and says so: rebuild it, or grow the storage. A full disk can grow again.
- **Turning backups on brings the limit**, with a reload, on database chart 0.6.4 or later. The log in the store begins
  then, so an instance that was behind already can miss a part of it: rebuild it if the page still names it. The portal never takes a
  database off its store again; a chart rendered without the backup block has no limit either.
- **A new database** has it from database chart 0.6.4. **A running one** gets it from `bump-chart`, or from the
  upgrade of a managed-services platform where the `Cluster` names none. PostgreSQL reloads it: nothing restarts. On a
  new chart it grows with the storage; what the platform upgrade wrote stays until the database takes the chart. One that
  had one instance at that upgrade and backups gets it with its next instances, because `SCALE_REPLICAS`
  [takes the provider's chart](#several-instances-on-a-small-site). With a backup store the operator configured it keeps its chart: use `bump-chart` first.
- **An instance that falls behind by more than that** reads the log from the backup store when the database has
  backups: CloudNativePG gives every instance a `restore_command` that asks the backup plugin, and the plugin reads
  the database's own store. PostgreSQL 15 to 17 then follows the primary directly again. **PostgreSQL 18 does not**:
  the instance goes on reading the store, some minutes behind, until it is rebuilt, because CloudNativePG 1.30.2 does
  not make its replication slot anew. Both are named on the page with **Rebuild**.
- **If all other instances fall that far behind at once, on PostgreSQL 18**, for example because their machines were
  away for long, writes on a database of three instances wait once they are back: they count as ready, and none
  confirms a write. Rebuild one, and writes go on.
- **A replication slot that a customer made**, for a change data capture tool for example, has the same limit on a database
  with several instances and backups. When its reader falls further behind the slot is lost, and the reader must start with a new copy.
- **What else fills the disk is not limited**: data, and the log that waits for a backup store that does not answer.

Tried with plain PostgreSQL containers (17.12 and 18.7): the limit takes effect with a reload, a replica that was
stopped for less than it follows again, and one that fell further behind reads the archive and then behaves as said
for its version. The rest is read in the sources of CloudNativePG 1.30.2 and its backup plugin 0.15.1. On a test site
a full database went on within a minute after its claims were enlarged by hand; the action itself has not run on a
lab.

### A larger disk for mysql

`RESIZE_STORAGE` and the autoscale tick grow a mysql database from database chart 0.6.4, which turns on
`enableVolumeExpansion` on its `PerconaServerMySQL`. Before that Percona's operator left the volumes as they were, while
the new size was stored and billed. On an older chart the action now answers `409` and changes nothing, and the tick
leaves the disk alone: use [`bump-chart`](#chart-pin--platform-update) first.

- **What the operator does:** it enlarges the volume claims of all instances at once, while they run, also when the
  database is not ready. Until they all have the size it makes no other change to the instances. Then it replaces the
  StatefulSet, whose volume size cannot be changed, and the pods stay.
- **It can restart the instances, one after another**, after that: when the new StatefulSet differs from the one the pods
  came from, for example after a parameter that needed a restart. The operator's own tests count with it. A database of one
  instance is away while it restarts. Grow it when that is acceptable.
- **The storage class must allow expansion.** Otherwise the operator writes an event on the claim, takes the size back
  on its own object and reports an error, and ArgoCD writes the size again. The database serves on and reads `DEGRADED`, and
  the size stays stored and billed. A quota that is used up does the same. Allow it on the class, or raise the quota.
- **`bump-chart` by itself restarts nothing** from chart 0.6.2 or 0.6.3; from an older one it replaces the pods. The
  upgrade of a managed-services platform changes no chart of a mysql database. A database whose size was raised on an older
  chart gets it on its volumes with the bump, as above.

Read in the source of Percona Operator for MySQL 1.3.1 (`pkg/controller/ps/volumes.go`). The field is there in every version
with the `ps.percona.com/v1` API that the chart uses. In one run with one instance the claim grew from 2 to 3 GiB without a
restart; the storage driver was not a real one. [Do not offer mysql yet](#what-was-tried-of-the-other-engines).

### When the CloudNativePG operator is lost too

This is about postgresql and ferretdb. Only the operator picks a new primary, and only the operator takes a lost replica
off the list the primary waits for. The platform runs it as one pod on a machine of the node group `system`. When that
machine is lost, Kubernetes by default waits 50 seconds until it calls the machine lost, and then before it starts the pod on another one: 30
seconds on a platform of release 0.18.0 or newer ([why](managed-services.md#a-system-machine-that-is-off)), so about 80 seconds in all, and 300 on an
older one or a database cluster you run yourself, so about six minutes. With no other `system` machine that has room, it starts when the lost one is back. Until it runs:

- **A primary that was lost at the same time is not replaced.** Nobody can write, with any number of instances.
- **A primary of three instances (chart 0.6.2 or later) that lost both replicas at the same time confirms no write.**
  This is the case where three instances share two Proxmox nodes, and the node with both replicas and the operator is
  the one that fails. With two instances, or with three on an older chart, that primary writes on.

This is read in the source of CloudNativePG 1.30.2 and in what the platform installs; it was not tried.

### When a database machine is lost: mariadb

Only mariadb-operator names a new primary, and it writes that on the `MariaDB` object, which the API server lets through
only when the operator's webhook agrees. Both run on the `dbaas` machines, so the machine of a primary can take them
along. A pod that has to be started on another machine first comes too late: the operator promotes only a replica that is
ready, and the replicas stop being ready some half a minute after they notice that the primary is gone. From then on the database has no
primary until the machine is back. So a second pod must be running already. That is needed for a takeover, and it is not
enough for one in every case: **plan for a MariaDB database whose writes stop until the lost machine is back.**

| `dbaas` machines of a managed-services platform | Operator and webhook | A MariaDB of several instances, when the machine of its primary is lost |
|---|---|---|
| 2 or more | two pods each, on different machines | another instance can take over by itself. When a machine was cut off at once, clients wrote again after 79 to 156 seconds, or after about 350 when it had both proxies of a database on a chart before 0.7.3. It did not in the cases under "What it does not cover" |
| 1, or a minimum of 1 with autoscale | one pod each | with one machine it stops with it: all its instances are there. A group that grew from a minimum of one still has one pod each, and when the lost machine held a primary and one of them, no instance takes over until the machine is back. Choose a minimum of two |

- **What the customer sees.** Open connections break and new ones fail until another instance takes the writes, at the same
  address, or until the machine is back. Until the machine is back or replaced, the page shows how many instances are ready and what the operator says, and
  the database takes no new password: the operator changes one only while every instance is ready, so the action answers `409`
  ([a new password of a MariaDB database](#a-new-password-of-a-mariadb-database)).
- **With two machines** the lost pods wait until the machine is back. Losing the second one meanwhile stops the operator. With three
  they start on the third after about half a minute more.
- **On a database cluster you run yourself** install the operator that way: `ha.enabled`, `webhook.ha.enabled`, a
  `podAntiAffinity` on `kubernetes.io/hostname` for each, and with exactly as many replicas as machines a rollout that stops
  a pod first (`strategy.rollingUpdate.maxSurge: 0`, `maxUnavailable: 1`).

**Tried** on a local cluster of three machines with the platform's settings of operator 26.10.2 and three instances of MariaDB 11.8, the
machine of the primary cut off without a goodbye. With the working operator pod and one webhook pod on it, a new primary was named
after about 130 seconds and the first write went through after 154. With the working operator pod elsewhere the first write took 79
seconds. With one pod of each, both on the lost machine, no write went through in four minutes. Kubernetes counts a machine as lost after 50 seconds; the rest is the replica that waits for the old primary for up to
a minute, and requests to the lost webhook pod. These are single measurements, not a promise, and no Proxmox node was involved.

**With the power gone** on two test sites of three database machines, six times the machine of the primary, before chart 0.7.3:

| The two proxies of the database | Clients wrote again after |
|---|---|
| on two machines | 88, 149, 150 and 156 seconds |
| both on the lost machine | 351 and 355 seconds, although another instance had taken over after 75 |

- **Why so long:** clients reach the database through its proxies, and Kubernetes leaves a pod on a lost machine for five minutes.
  Both were on one machine since the loss before: memory was short, and the chart did not ask for two machines.
- **From chart 0.7.3 on the proxies leave after 30 seconds**, unless `scheduling.tolerations` names `node.kubernetes.io/not-ready` or
  `node.kubernetes.io/unreachable` itself, **and go to two machines where both have room**. On a local cluster, where the machine
  of both proxies was stopped hard, two new ones were ready on two machines after 75 to 93 seconds, and after 344 to 364 with the settings of 0.7.2.
  That is the proxies alone: writes also wait for the takeover. It was not tried on a test site yet.
- **Where only one machine has room both go there**, and Kubernetes moves none of them later. Once there is room again, delete one of the two
  while the other is ready: `kubectl -n pc-db-<project> delete pod <id>-haproxy-<...>`. The new one goes to the other machine.
- **A machine that Kubernetes does not hear from for about 80 seconds loses its proxies too**, also when it still runs: when
  it is back their open connections are closed.

**What it does not cover:**

- **A primary that still closes its connections before its machine is gone.** The replicas then notice at once, and are no longer
  ready when Kubernetes gives the machine up after 50 seconds. The operator promotes only a ready one, so no instance takes over
  until the machine is back. This happened in one of two such tries, and two pods of the operator do not change it.
- **A machine that hangs but still answers on the network.** The operator waits for the server on it without a limit. In one try nobody took over within
  three minutes; the database went on when the machine did.
- **The third instance after a takeover.** It can fail to follow the new primary (error 1236), and is then not ready. From chart
  0.7.0 on the operator [makes it again](#a-mariadb-database-from-chart-070) when the database has backups; before, somebody has to
  [repair it](#a-mariadb-replica-that-cannot-follow-on-an-older-chart). Until then one more loss can stop the database
  ([what to do](#a-primary-that-goes-away-while-a-replica-is-broken)), and it takes no new password.

### Several instances on a small site

Where the instances of a database go is the provider's setting, and which instance counts an engine offers is
`config.database.engines.<engine>.replicas`. What fits which site:

| Site | `zoneKey` | `antiAffinity` | Three instances |
|---|---|---|---|
| 3 or more Proxmox nodes with database machines | `topology.kubernetes.io/zone` | `required` | on any chart |
| fewer nodes, 3 or more database machines | `kubernetes.io/hostname` | `preferred` | on any chart |
| fewer of both | `kubernetes.io/hostname` | `preferred` | from database chart 0.6.2 |

The offer is `[1, 3]` in all three. On an older chart the portal holds a new database to the number of machines
(`databaseMaxNewReplicas` in the service list, and a `400` at create). To offer less, write less into `replicas`.

On a managed-services platform each run writes `replicas` and the three keys of `scheduling` from the `dbaas` group, over
what is there; `machines` is the group's count, and its minimum when it autoscales. Elsewhere they are yours to write
([how](#one-key-of-the-database-block)).

- A chart before 0.6.2 does not read `antiAffinity`: it always puts each instance on a machine of its own.
- `SCALE_REPLICAS` writes the provider's placement when it adds instances, so a database made with one instance, or
  before the provider had a placement, gets the current one; a setting the provider no longer has goes back to the
  chart's default. A lower count changes no placement.
- **A postgresql or ferretdb database on a chart older than 0.6.2 takes the provider's chart in the same change**, when
  that is 0.6.2 or later: with the older one its primary restarts in place, without a switchover, and its instances cannot share a
  machine. So does one with backups on a chart older than 0.6.4 when the provider's is that or later: the older one has no
  [limit of the log](#when-the-disk-is-full). The new chart by itself restarts neither engine. Three cases keep the chart: a lower count, a database with a
  backup block on a store the operator configured, and a database on a chart before 0.5.1, which named older PostgreSQL
  images. For the last two use `bump-chart` first, the last with
  [parameters set by hand](#silent-connections) if it has several instances. Every other engine keeps its chart.
- It answers `409` in one case: the location is `preferred`, `machines` is lower than the count asked for (or not
  set), and the database is still on a chart older than 0.6.2 after that. Move it to the provider's chart first
  ([bump-chart](#chart-pin--platform-update)).
- **What happens to the instance that runs.** CloudNativePG first makes the new instances and waits until they are
  ready. If the placement of the old one then differs, it replaces that pod once, as in a
  [planned restart](#planned-restarts): new connections are refused for 5 seconds, or for up to 180 on a database that
  still has the long shutdown (`shutdown_wait_seconds`), and then until an instance takes writes again. The scale dialog
  names the seconds of the database. `kubernetes.io/hostname` with `preferred` is CloudNativePG's own default, so there nothing
  is replaced (read in the source of CloudNativePG 1.30.2, not run on a lab).
- **What it does not survive.** With fewer than three nodes, several instances can run on one node and stop together
  with it. The project's service list says so in `databasePlacementNote`, and the console shows it at create and in
  the scale dialog. A postgresql or ferretdb primary that is left alone can also have to
  [wait for the operator](#when-the-cloudnativepg-operator-is-lost-too).

### Actions a database does not take now

All of these answer `409` and change nothing. They are decided on the database's Application as it is at that moment.

- **`UPGRADE` and `SET_PARAMETERS` wait for an earlier change**: `An earlier change of this database is not applied
  yet. Wait until it is, then try again`. With several instances and chart 0.6.2 or later CloudNativePG refuses a new
  image and new parameters in one change, and that change would then never be applied. "Applied" means that ArgoCD has
  put the current settings on the cluster; the database need not be healthy. There is one exception:
  `SET_PARAMETERS` with exactly the parameters that were applied last is taken whatever else waits, except for the MariaDB
  databases of the next point. So parameters that the operator refused can be taken back; the refusal names the ones to
  send. Set the right ones after that.
- **`RESIZE_STORAGE`, `SCALE_REPLICAS` and turning backups on wait for a new version of a postgresql or ferretdb database**
  (`A new version of this database is not applied yet`), a new system image or chart included, for the same reason: from chart 0.6.4 the
  [limit of the log](#when-the-disk-is-full) moves with the storage and comes with the second instance and with backups. The autoscale tick leaves the disk alone meanwhile. They wait only
  until the `Cluster` has the version, not until the database is healthy. A database with a full disk is grown also when ArgoCD tried
  the new version and failed: waiting does not help it.
- **`RESIZE_STORAGE` of a mysql database** is refused on a chart before 0.6.4, where its volumes
  [would not grow](#a-larger-disk-for-mysql).
- **`UPGRADE` waits until a system image update is over**, that is until no instance runs the old image and the primary runs
  the new one. So on a database whose image was updated it also waits while the primary is away for another reason.
  A rebuild job also holds `UPGRADE`, another `UPDATE_SYSTEM_IMAGE` and a restore from acceptance until every instance runs
  the requested image, for at most 30 minutes after the request for that image. After that the job keeps waiting without
  rebuilding or holding these actions. An index that fails to build holds none of them.
  `UPDATE_SYSTEM_IMAGE` itself has [its own list](managed-postgresql-version-baseline.md#update-in-place-the-owner).
- **A MariaDB database with several instances is not restarted before chart 0.6.2 is on the cluster**: `RESTART`,
  `RESIZE` and `SET_PARAMETERS` are refused (`UPGRADE` always is, with `400`), and the autoscale tick leaves its CPU and
  memory alone. On an older chart the application's user may write on a read-only server, and writes that reach the old primary while the
  operator moves it are lost. No confirmation overrides this. Move the database to chart 0.6.2 or later. The actions are
  taken again when a sync with that chart has succeeded. That sync ends only once the database's proxies are replaced,
  which closes the connections that hold the old right. From then on the actions are taken also while the database is
  down. If that sync failed, repair the cause and sync the Application again.
- **Such a database does not move to chart 0.7.0 or later either** (`bump-chart` for one answers `409`, for all it lists the
  database under `errors`): that move restarts it before it changes the right. Go in two steps: put 0.6.2, 0.6.3 or 0.6.4 on
  the provider, `bump-chart`, wait until the Application's sync has succeeded, then the same with 0.7.0. A database that has
  one of the three fully applied goes straight to 0.7.0.
- **A MariaDB database with several instances of which one is not ready or cannot follow the primary** does not move to chart
  0.7.0 or later, and on such a chart its backups cannot be turned on. Right after an error a replica still counts as ready, so
  the portal looks at the errors too (`lastSQLErrno`, and `lastIOErrno` below 2000: one of the connection goes by itself). Both
  changes bring the repair of a replica together with settings that restart the instances. The restart waits until every instance
  is ready, and the repair needs a backup, which the operator does not take while a restart is pending: now and then neither ends. Wait until all instances are ready and follow, or
  [repair the replica first](#a-mariadb-replica-that-cannot-follow-on-an-older-chart). A database without backups has no such
  repair, on any chart: copy its data with a dump into a new database.
- **A MariaDB database whose replica has an error is not restarted before the repair of that replica has begun** (from chart
  0.7.0, with several instances and backups). mariadb-operator begins it about five minutes after the error. Until then
  `RESTART`, `RESIZE`, `SET_PARAMETERS`, `RESIZE_STORAGE` and `bump-chart` are refused, and the autoscale tick leaves the
  database alone. A change made before would [stop the repair for good](#a-repair-that-a-restart-stopped). Try again after a few
  minutes: once the repair has begun every change is taken, and applied when the repair is over. When a second replica has an
  error meanwhile, changes are refused again until that error is five minutes old, because the repair that runs does not take it
  along before. Three states hold nothing, because the change can be what helps: the replica only cannot reach the primary, an
  instance does not start, or an earlier change is still on its way to the instances, such as a wrong parameter that has to go
  back.
- **What the `app` user of MariaDB may no longer do** from chart 0.6.2 on: write while the server is read-only
  (`READ ONLY ADMIN`), give that right to others and, on 10.6, anything that needs `SUPER`, such as `SET GLOBAL`. Set
  parameters in the console instead.

### A MariaDB database from chart 0.7.0

A managed-services platform sells MariaDB from this chart on ([how](managed-services.md#database-engines-beyond-postgresql)). What it changes:

- **Connections.** `max_connections` is the only limit. Before, `app` had 20 connections at most and a customer's own user 10,
  and the proxy stopped at 1,024. It now takes 5,000, the most that `max_connections` can be set to; each of the two proxies
  of a database with several instances does. A setting that high needs memory for it.
- **The buffer pool** (`innodb_buffer_pool_size`) is half of the database's memory, not 128 MiB, unless its owner sets it.
- **Binary logs**, which a database with several instances writes, go after three days, and on 11.4 and 11.8 from a fifth of
  the disk on, **when the database has backups**. Before, they stayed until the disk was full. The server keeps them while no
  replica is connected, so with both replicas away they can still fill the disk: repair the replicas first. On 10.6 and 10.11
  only the three days hold, so a database that writes a lot can fill its disk before.
- **A larger disk restarts the instances** of a database with several instances and backups, one after the other, because the
  limit of the logs follows the size of the disk. On older charts, with one instance or without backups, it restarts nothing.
  Read from the chart and the source of mariadb-operator, not run: the volumes grow first. The row says
  `database.storage_restarts: true` for such a database, and the storage dialog tells its owner.
- **Grow the disk before it is full**, or turn [autoscale](#vertical-autoscale-opt-in-surcharge-priced) on with a largest storage
  size where it is offered. A replica without room stops with an error like any other. With backups the portal then refuses the larger disk for the
  about five minutes [until the repair has begun](#actions-a-database-does-not-take-now), the growth waits for that repair, and
  the primary fills meanwhile. Read from the code, not run. On older charts the volumes grew at once.
- **Without backups the logs stay for good**, as on older charts. A replica that was away needs them to follow again, and
  without a backup store nothing can make it again. The price is the disk: every change stays in the logs of each instance
  until the disk is full. Turn backups on, or watch the disk.
- **A replica that cannot follow is made again** by the operator, when the database has backups: at once when the primary no
  longer has the log it needs, and after five minutes of any other replication error. In these minutes the portal
  [refuses changes that restart the database](#actions-a-database-does-not-take-now). The operator takes a backup from another
  replica, or from the primary when there is none, then stops the replica, empties it and restores the newest backup. The
  primary is not touched. The backup stays in the store like any other, and counts as one of the three of 24 hours. The repair
  needs room for its copies as a restore does. For a database that is too large for it **the repair does not end**: the
  replica stays away, the database reads as not ready, and the operator applies no restart, new size or new parameters until
  the replica is back. The primary goes on serving. A platform operator gives the machines a larger disk and raises
  `mariadbStagingGi`, which an apply does on a managed-services platform. The repair that failed keeps the old figure, in the objects that mariadb-operator made for it
  (`PhysicalBackup` `<id>-pb-recovery` and the job `<id>-<n>-pb-init`): by its source it starts again only once they are gone.
  That was not tried. A backup that such a repair took can be in the list although a restore needs more room than this
  location has.
- **Backups and restores have a limit on the machine's disk.** Both are copied to the system disk of a database machine
  first. A job asks for all of `config.database.mariadbStagingGi`, which a managed-services platform sets to half of the disk, and
  for 20 GiB, **whatever size the disk has**, where the provider has no such key. With half of the disk two never run on one
  machine: the second waits, and shows as `pending`. A backup may use 45 % of the figure, so that it can be restored in the whole.
- **A backup needs no memory to give away** (chart 0.7.1). Its job runs beside the instance it reads and nowhere else. On 0.7.0 it asked
  for 128 MiB, so on a machine whose memory databases had taken it waited for ever, and so did the replica that was to be made from
  it: after the loss of one machine a database of three had one instance left. The job now asks for next to nothing and may take
  1 GiB. When the machine really runs short, Linux ends the job before a database, and the job is tried again, five times. The
  replica it reads goes on meanwhile. The restore into a new database still asks for the size of the database.
- **A proxy asks for little** (chart 0.7.3): 100m CPU and 64 MiB, and it may take 2 CPUs and 3 GiB. Before, it asked for 250m
  and 1 GiB and could take no more, which could [keep a replica away](#a-mariadb-replica-that-waits-for-room). A database with several
  instances has two proxies, so it needs 200m CPU and 128 MiB beside its instances; one with a single instance has one proxy.
  - **What it takes**, measured with the chart's configuration and 2 CPUs: 30 MiB with 300 connections that asked 32,000 short queries a
    second, 96 MiB with 5,000 connections, 0.5 GiB with 300 uploads at full speed, and 1.7 GiB with 5,000 connections that moved data
    both ways. At 250m CPU a proxy fell behind from about 6,000 short queries a second on.
  - **3 GiB is not enough for 5,000 transfers that stop half way.** Linux counts the network buffers of a connection as memory of the
    proxy, and they grow to some MiB when one side stops reading. 300 such connections took 1.0 to 1.4 GiB, which was too much
    for a proxy before 0.7.3. 1,500 took 2.4 GiB, and with 5,000 Linux ended the proxy: all its connections are cut, and it starts
    again. A smaller fixed size for the buffers would prevent that, and would slow every load from afar down: from a client 10 ms away one
    transfer moved 8 MiB a second with it, and more than 300 without.
  - When a machine really runs short of memory, Linux ends a proxy there before a database.
- **The two proxies of a database keep to two machines where both have room, and leave a lost machine early** (chart 0.7.3).
  [What that changes](#when-a-database-machine-is-lost-mariadb) when a machine is lost.
- **A job that fills a replica and is killed while it unpacks the backup does not recover**: each new try fails with
  `Can't open backup-my.cnf`, and the operator waits for it for ever. Delete the job, `kubectl -n pc-db-<project> delete job <id>-<n>-pb-init`:
  by its source the operator then makes a new one. That job runs in the room that the replica's own pod holds, so a machine
  that is short of memory is not a likely cause.
- **How much data can be backed up** is an estimate, for data that does not compress, from a run without other writes: about a
  tenth of the disk when the figure is half of it, 4 GiB with 40 GiB and 16 GiB with 160 GiB. With the default of 20 it is about
  **4 GiB on any disk**. A run that needs more is stopped,
  tried again up to five times, and shows as failed. The kubelet measures only every now and then, so a copy that is over the
  limit for a short time can pass; do not plan with it. A backup job, also the one for a replica, may take 12 hours, waiting
  included; before, it was stopped after one. A restore has no such deadline.
- **A restore goes to a machine that has room for the database.** The job that lays the backup on the volume is the first pod
  there, and a volume on a machine's own storage cannot move. That job now asks for the CPU and memory of the database, so it waits
  until a machine has both, and the page says `Waiting for room on the database nodes`. A database that starts in the seconds
  between the end of the job and the start of the new database can still take that room.
  **On older charts the job asked for nothing**, and the volume could be made on a machine without room: the new database then
  waits for ever and is billed. Such a copy does not move. Make room on that machine, or delete the copy and restore again.
- **System tables** are upgraded when a server of a newer series starts. A restored database, and a replica that was made
  again, are checked at their first start too: that takes about 20 seconds more, and the row can say ready some seconds before
  the database takes connections.
- **Images:** 11.8.10 and 11.4.14, pinned by digest like the proxy. 10.6 and 10.11 keep theirs.

**Moving a database to it** (`bump-chart`) restarts it. One instance is away while it starts. With several the replicas restart
first and the primary last, after a handover. The proxies are replaced, which closes open connections. A database with backups
takes one full backup. Nothing moves by itself: a database keeps its chart until an operator moves it. Tried on a local
cluster ([the drill](ci-release.md#the-mariadb-drill)) from 0.6.2 and 0.6.4, for a database whose schedule change had been
refused, a restored one, one on 10.11 with three instances, and one whose restore had asked for a replay (portals up to
v0.16).

A database with several instances must have chart 0.6.2, 0.6.3 or 0.6.4 fully applied before, and all its instances ready and without a
replication error ([why](#actions-a-database-does-not-take-now)).

**On a database cluster you run yourself look at the system disks of the database machines before you move databases**: until
`config.database.mariadbStagingGi` is set, each job asks for 20 GiB. Send [the whole block](#one-key-of-the-database-block) for it: a body with this key
alone takes the databases of the location off sale.

| System disk of a machine | Without the key | Set it to |
|---|---|---|
| About 22 GiB or less | No backup, restore or repair ever finds a machine with room. A backup waits 12 hours and fails. On older charts they ran | Half of the disk, for example 10 |
| Between that and 40 GiB | They run, and may take more than half of the disk | Half of the disk |
| 40 GiB | As it should be: about 4 GiB of data | Nothing |
| 160 GiB | Backups are stopped from about 4 GiB of data on, not from 16 | 80 |

### A new figure for the databases that exist

The databases that are there do not follow the provider's `mariadbStagingGi` by themselves. On a managed-services platform the run
that brings chart 0.7.0 writes the figure, and each apply after a change of the disk of the `dbaas` machines writes another one.
A database takes it with its next `SET_BACKUP` or `CREATE_BACKUP`, which its owner does, or when you ask for it:

```
POST /api/v1/admin/service/{id}/db-clusters/{clusterId}/bump-chart
```

This works for a database that has the provider's chart already: only the figure changes then, no instance restarts, and one full
backup is taken. `POST .../db-clusters/bump-chart` for all does not do it, because it leaves out the databases that have that chart.

- **After you made the disk smaller, do it for each MariaDB database.** Until then its jobs ask for the room of the larger disk, no
  machine has it, and the backups fail after 12 hours.
- **After you made it larger, do it too.** Until then a database keeps the smaller room, and a backup of more data is stopped.
- **A figure that you set by hand comes first.** An apply leaves it, whatever the disk is. Where it is more than half of the new disk,
  set it lower, or to `0` and apply, before you do the databases: they would only get the same figure again. Send
  [the whole block](#one-key-of-the-database-block) for it. The operator console warns beside **Sell MariaDB**.

### A repair that a restart stopped

The portal knows of a replica's error from mariadb-operator, about half a minute after it happened. A restart in that half
minute, or one made past the portal, can meet the repair. The restart then waits for the replica, the repair for a backup, and
the operator takes no backup while a restart waits, the scheduled ones neither. None of it ends by itself. See what the
operator says:

```
kubectl -n pc-db-<project> get mariadb <id> -o jsonpath='{.status.currentPrimary}{"\n"}{range .status.conditions[*]}{.type}: {.status} {.reason}{"\n"}{end}{.status.replication.replicas}{"\n"}'
```

It is this case when `Updated: False PendingUpdate` or `Updating` stays for more than ten minutes, and the last line has a
`lastIOErrno` or `lastSQLErrno` that is not 0. (Without such an error an instance does not start: set the last parameter back in the
console.) The way out is to take the restart back until the repair is over; the operator makes it again afterwards. Only this
database is without its operator meanwhile, and it goes on serving:

```
# 1. The operator leaves this database alone.
kubectl -n pc-db-<project> patch mariadb <id> --type merge -p '{"spec":{"suspend":true}}'
# 2. Which revision each instance runs, and the number of the one that the primary (currentPrimary above) runs.
kubectl -n pc-db-<project> get pods -l app.kubernetes.io/name=mariadb,app.kubernetes.io/instance=<id> -L controller-revision-hash
kubectl -n pc-db-<project> get controllerrevision <the value of the primary> -o jsonpath='{.revision}{"\n"}'
# 3. The settings go back to that number.
kubectl -n pc-db-<project> rollout undo statefulset/<id> --to-revision=<number>
# 4. Each replica whose value is not the primary's was restarted already. Delete its pod, and never the primary's.
kubectl -n pc-db-<project> delete pod <id>-<n>
# 5. The operator goes on: first the repair, then the restart.
kubectl -n pc-db-<project> patch mariadb <id> --type merge -p '{"spec":{"suspend":false}}'
```

- **Name the number.** `rollout undo` without `--to-revision` goes back one change. After two changes, such as a restart and a new
  parameter, that is the first of them and not what the primary runs, and the database stays as it is.
- **Without steps 1 and 4** it did not help where a replica was restarted already: the operator wrote the restart again.
- **Tried** on a local cluster in nine databases that were stuck in the three states (nothing restarted yet, a replica restarted,
  and a second change after that): each was whole within three minutes, with its rows and with the restart done. ArgoCD was not
  there; it leaves a field that the chart does not set, such as `suspend`. Look that it is off again at the end.

### A primary that goes away while a replica is broken

**With all replicas healthy** the writes move to another instance by themselves: when the pod of the primary was deleted, the first
write went through after 4 to 12 seconds (six tries on a local cluster). Count on half a minute, and on
[longer when its machine is lost](#when-a-database-machine-is-lost-mariadb).

**While a replica has an error or is being made again, mariadb-operator 26.10.2 does not cope with the loss of the primary as well, and the
database can stay read-only until you act.** That holds on every chart, and ProxCloud does not repair it. So do not delete the pod of
the primary then, and do not drain or restart its machine: look first that `MariaDB` objects are `READY`
(`kubectl get mariadbs.k8s.mariadb.com -A`). Of ten tries on a local cluster one came back whole by itself.

- In six of them nobody could write: the operator began to move the writes, waited for every replica, the broken one too, and
  kept the old primary read-only once it was back (`PrimarySwitched: False` for more than a few minutes). Name the old primary
  again, with the number at the end of `currentPrimary`. Writes came back within four minutes in four of five:

  ```
  kubectl -n pc-db-<project> patch mariadb <id> --type merge -p '{"spec":{"replication":{"primary":{"podIndex":<number>}}}}'
  ```
- In three the writes moved to another instance, and the replicas did not come back. Copy the data with a dump into a new
  database.

### A MariaDB replica that cannot follow, on an older chart

Before chart 0.7.0 nothing repairs a replica whose place in the logs is gone (`Got fatal error 1236`): it restarts for ever, the
database is not ready, and it does not move to 0.7.0. Nor does anything repair one that stopped at another error, such as a row
that is there already (1062), though it can count as ready for a while. When the database has backups, an operator of the platform can have
mariadb-operator make the replica again:

```
kubectl -n pc-db-<project> get physicalbackups          # the object of this database: <id>-backup or <id>-b-<hash>
kubectl -n pc-db-<project> patch mariadb <id> --type merge -p '{"spec":{"replication":{"replica":{
  "bootstrapFrom":{"physicalBackupTemplateRef":{"name":"<that object>"}},"recovery":{"enabled":true}}}}}'
```

The operator takes one full backup for it, empties the replica and restores it there. The primary and the other replica do not
restart. The copies have no limit on the machine's disk on these charts: look first that there is room for about three and a
half times the data. When all instances are ready, `bump-chart` to 0.7.0 replaces the two settings by its own. Without
backups there is no such way: copy the data with a dump into a new database. The primary goes on serving meanwhile; do not
[delete its pod](#a-primary-that-goes-away-while-a-replica-is-broken) before the replica is back. Run in
[the drill](ci-release.md#the-mariadb-drill) on 0.6.2 and 0.6.4.

### A MariaDB replica that waits for room

On a chart before 0.7.3 each proxy of a MariaDB database asks for 1 GiB. When a machine is lost, its proxies look for a free GiB on the
other machines. A replica there that is stopped, or that the operator makes again, can then lose its room to such a proxy. Its volume stays
where it is, so it waits for ever: its pod is `Pending` with `Insufficient memory`, and the `MariaDB` object is not ready, for example with
`Recovering replicas`. This happened on two test sites with three database machines of 8 GiB. The primary goes on serving.

Find the proxy that has the room, and look at the database it belongs to. That can be another one than the database that waits:

```
# 1. Where the volume of the replica is.
kubectl get pv $(kubectl -n pc-db-<project> get pvc storage-<id>-<n> -o jsonpath='{.spec.volumeName}') -o jsonpath='{.spec.nodeAffinity}{"\n"}'
# 2. The proxies of all databases, with their machines. The last column is the database.
kubectl get pods -A -l app.kubernetes.io/name=mariadb-haproxy -o wide -L app.kubernetes.io/instance
# 3. All proxies of the database whose proxy is on that machine.
kubectl -n <its namespace> get pods -l app.kubernetes.io/name=mariadb-haproxy,app.kubernetes.io/instance=<its id>
```

- **Another proxy of the same database is ready** (`1/1` and `Running`; `0/1` or `Terminating` is not): delete the one on that machine,
  `kubectl -n <its namespace> delete pod <its id>-haproxy-<...>`. Its connections are cut, and the new one can wait for room. The other one
  serves meanwhile.
- **It is the only ready one**, as always with a database of one instance: **do not delete it.** The replica takes the room, the new proxy
  finds none, and nobody reaches that database until there is room again. Move that database to 0.7.3 with `bump-chart` instead, when all
  its instances are ready. The new proxy needs 64 MiB, starts beside the old one, and then the old one goes with its GiB. From a chart
  before 0.7.2 with several instances, or before 0.7.0 with one, this
  [restarts the database](#a-mariadb-database-from-chart-070). If it cannot move, make room on that machine in another way, for
  example with a smaller size for another database there.
- **Moving the database that waits does not help it**, because ArgoCD replaces its proxies only once every instance is ready.

Then look that the replica is `Running`, that the `MariaDB` object is ready, and that the database whose proxy you replaced has a ready one.
When the new proxy took the same room again before the replica, delete that one too, by the same rule.

Tried on a local cluster on a full machine. One of two proxies deleted: ten of ten times the replica was back, with its rows and with the
other proxy ready all the time. The only proxy of another database had the room and that database moved to 0.7.3: four of four times the
replica was back after about ten seconds, and the address had a ready proxy all the time. When that proxy was deleted instead and the other
machines were full too, the address had none for as long as the replica ran.

Move the other databases with `bump-chart` too: the next loss of a machine then needs less room. **If the machine of a primary stopped hard and
its database has a chart before 0.7.2, [compare its instances](#a-mariadb-whose-replicas-lack-rows) before.**

**From 0.7.3 on this is rare, and still possible.** A proxy takes 64 MiB, and nothing keeps the place of an instance free while it is away. So
leave 64 MiB of memory and 100m CPU unrequested on each database machine for every proxy that can move there when another machine is
lost (`kubectl describe node <machine>`, `Allocated resources`), and look after such a loss that every `MariaDB` object is ready again. A
replica that waits all the same gets out as above, except that a move to 0.7.3 frees nothing any more.

### A MariaDB whose replicas lack rows

On a chart before 0.7.2 the primary of a database with several instances did not wait for its binary log to be on the disk. When its
machine stopped hard, by a power cut or a forced stop, the end of the log could be gone while the rows stayed in its tables. It then gave the same
numbers (GTIDs) out again, and the replicas skipped the writes that got them. In a test a primary had 8,426 rows and its replica 200, and the replica
reported no error and no delay. The portal cannot see this either.

So compare the instances before you move such a database with `bump-chart`, because the update makes a replica the primary, and also when the machine of a primary stopped
hard at any time before:

```
for i in 0 1 2; do kubectl -n pc-db-<project> exec <id>-$i -c mariadb -- sh -c \
  'mariadb -uroot -p"$MARIADB_ROOT_PASSWORD" -N -e "CHECKSUM TABLE <database>.<table>"'; done
```

Do it while nobody writes. When the instances differ, the one that takes the writes now (`kubectl -n pc-db-<project> get mariadb <id>`, column
`PRIMARY`) has the rows: copy them with a dump into a new database, and do not restart, resize or move the old one before that. From 0.7.2 on
this does not happen: in 52 power cuts of a test machine, on all four MariaDB versions, no confirmed write was gone and the log had
every row of the table.

### What a MariaDB database does not take

These answer `400` and change nothing:

- **`SCALE_REPLICAS`.** mariadb-operator copies the data to added instances only where replication ran before, and one
  instance has none: the new ones would start empty, and a failover to one of them would lose the rows. With fewer
  instances the first pod stays, whichever one takes the writes. Choose the number when you create the database. For an
  existing one create a new database with the number you want and copy the data with a dump (`mariadb-dump`). The address
  changes, what is written after the dump is missing, and both databases cost money until the old one is deleted. A restore
  is no way from one instance to more ([why](#what-a-mariadb-restore-needs-of-its-source)); from several to one it is.
- **`UPGRADE`.** A database stays on its version. The backups of the old version stay in its folder, and nothing would keep
  a restore from reading them as the new one's. Copy the data with a dump into a new database of the version you want.
  Both ways need an engine that the location still sells: where the catalog says `closed`, no new, empty database can be made.
- **`MANAGE_ACCESS` with `backupFirst: true`.** The backup would run after the change, and removing a logical database
  deletes its data. Make a dump first, or take a backup and wait until it is completed, then make the change without
  `backupFirst`. The customer's console does the second with one button, **Back up, then remove**: it waits for a file
  whose run began after the request, and sends the change only when that file can be restored at this location. Nothing on the
  server waits, so closing the window ends it and removes nothing. The change goes with `expected`, the lists the window was
  opened with, so a database that somebody else added meanwhile is not dropped: the API answers `409` instead.
  To get the data back, restore that backup into a new database, while the source exists.

New databases get the versions of the provider's catalog; MariaDB is offered in 11.8. Databases on 10.6, 10.11 and 11.4
keep running and keep their backups, also where the catalog does not list their version. The row of a
MariaDB database carries `replicas_ready` and, while it is not ready, what its operator says in `status_message`.

### A new password of a MariaDB database

`RESET_PASSWORD` and `RESET_USER_PASSWORD` answer with a password only when the server takes it, usually after a few
seconds. mariadb-operator changes the account from the Secret, and says nowhere that it did. So the portal has the operator
sign in with the new password (a `Connection` object, removed afterwards), sees that the operator tries it, writes the password
into the database's Secret and waits for that login, until 35 seconds after the request. If it does not work by then, the portal puts the old
password back and has the operator sign in with that one, too. The whole action ends within 55 seconds.

| Answer | When | The old password |
|---|---|---|
| `200` with the password | the login worked | refused from now on; open connections stay |
| `409` | an instance is not ready: the operator changes passwords only while all are | works, nothing was written |
| `409` | the provider's credential may not make a `Connection`, or not read it | works, nothing was written |
| `409` | another request is resetting this password | that request decides |
| `503`, "nothing was changed" | the operator or its webhook does not answer | works, nothing was written |
| `503`, "it was checked and works" | the server did not take the new one in time | is back, and a login with it worked |
| `503`, "could not be checked yet" | the server did not take the new one in time, and the operator, an instance or the cluster went away meanwhile | is being put back. The server may have taken the new one, and then refuses the old one until the operator works and all instances are ready |

- **After the last answer** the Secret has the annotation `proxcloud.io/password-reset` and the old password under the key
  `previous-password`, both written together with the new one. As long as they are there, `GET_CONNECTION_INFO` answers `409` and shows no password.
  From two minutes after the request on the next reset may take over, and the periodic sweep, a [maintenance job](jobs-scheduling.md#maintenance-jobs), puts the old one back,
  checks it and ends the reset, also when the API was restarted in between. A customer who is refused with the old password resets it again once
  all instances are ready.
- **Two resets of one account at a time** cannot mix: each writes only over the Secret it has read, and the second gets `409`.
- **The Secret needs the operator's label** `k8s.mariadb.com/watch`. Without it the operator looks at a changed Secret after
  10 to 11 hours. A database from before v0.18.0 gets the label with its next reset.
- **The right it needs:** `list`, `create` and `patch` on `connections.k8s.mariadb.com`. A managed-services platform gets it with
  platform chart 0.1.9. On a database cluster you run yourself, apply [rbac.yaml](../deploy/dbaas-cluster/rbac.yaml) again.
- **The other two passwords are the operator's.** It signs in with `<id>-root`, and nothing in ProxCloud changes that one. By hand: change the key `password` of that Secret while every instance is ready, and give it the label; the
  operator then changes the server and its own copy, the Secret with the internal root password. Never change that copy: the operator could not
  sign in any more. The password of the replication account (`<id>-repl-password`, several instances) is not watched at all:
  the operator writes it to the primary and the replicas only when it sets replication up or moves the primary. Leave it.

Read in the source of mariadb-operator 26.10.2 (`internal/controller/user_controller.go`, `connection_controller.go`,
`mariadb_controller_root_password.go`, `pkg/controller/sql`, `pkg/controller/replication`). Tried on a
local cluster with three instances: the answer came after about a second, the new password worked and the old one was refused; with an
instance away and with the webhook away nothing changed. The check of the old password after it was put back, and what the sync does with a
reset that stayed open, ran only in tests against a fake cluster.

### A removed PostgreSQL user

CloudNativePG manages the roles in the list of its `Cluster` and leaves every other role as it is. Until v0.20.0
`MANAGE_ACCESS` only took a removed user out of that list, so the role kept its login, its password and its memberships: **the
user could still sign in**. From v0.20.0 a removal goes like this, on every chart version that has users (0.5.0 and later), without a
new chart:

1. The request writes a random password that nobody gets into the user's Secret, and the user stays in the values as
   `{name, removed: true}`, which every chart renders as a role without `inRoles`. CloudNativePG sets the password and takes away the
   memberships that the portal gave. This takes some seconds as a rule, and about a minute at most while the database runs.
2. The [maintenance job](jobs-scheduling.md#maintenance-jobs) `databaseUsers` looks every minute. When the `Cluster` says that the
   server has this password (`status.managedRolesStatus`), the user leaves the list and the Secret is deleted.
3. The next run signs in to the database, takes the login of the role away (`NOLOGIN PASSWORD NULL`) and ends its open
   connections. This needs the way from the portal to the database that extensions and system image updates use. Without it the job
   tries for ten minutes and then logs the warning `the passwords of removed users no longer work`, with the database and the names. The old password
   is refused all the same, but **connections that are open stay until they close**.

The role itself stays, with every table and other object it owns, and with what somebody granted it by SQL.

- **While it lasts** the row of the database has `database.removing_users: [{name, message?}]`, and the console shows **Being
  removed**. `message` is what CloudNativePG says when it cannot change the role. A restart of the API or a database that is
  away delays the removal; the job goes on with it.
- **A user who is added again** with the same name gets a new password that works at once, also during the removal.
- The annotation `proxcloud.io/removed-users` on the database's Application holds the names between steps 2 and 3. Leave it alone.

**Users that were removed before v0.20.0 can still sign in**, and so can those that a restore brings back. The portal does
not lock them by itself, because a customer may have made a role with SQL on purpose. The console lists such roles
under **Databases & users** as **Can still sign in, not managed here**, each with **Remove**, which does step 3 at once. The API has
`LIST_UNMANAGED_USERS` and `REMOVE_UNMANAGED_USER`. PostgreSQL's and CloudNativePG's own roles and `app` are not listed. With SQL, as `postgres`:

```sql
SELECT rolname FROM pg_roles WHERE rolcanlogin;
ALTER ROLE "old_user" NOLOGIN PASSWORD NULL;
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'old_user';
```

The first one also lists `postgres`, `app`, `streaming_replica` and the users in the portal's list: leave those. `NOLOGIN` does not hold for a
user in the list, because CloudNativePG gives the login back.

The other engines were not affected:

| Engine | A removed user |
|---|---|
| MariaDB | mariadb-operator drops the user. Connections that are open stay until they close |
| OpenSearch | the operator deletes the user through the security API |
| Valkey | the user leaves the ACL file, which the operator loads again; Valkey then closes the user's connections |
| MySQL, FerretDB, Kafka | the portal manages no users besides the account of the connection details |

Read in the source of CloudNativePG 1.29.1 (`internal/management/controller/roles`) and of the other operators. The SQL ran against
PostgreSQL 17; the steps with CloudNativePG ran in tests against a fake that keeps a role out of the list as it is.

## Vertical autoscale (opt-in, surcharge-priced)

`SET_AUTOSCALE {enabled, maxCpu, maxMemoryGiB, maxStorageGiB}` — for every engine, on a DB cluster that you set up
yourself with the prerequisites below.

**Not on a managed-services platform.** A platform run installs no VerticalPodAutoscaler. From v0.17.1 on
`enabled: true` answers `400` with the reason on a provider that a platform run registered, for every engine, and the
console says so on the database's page (`databaseAutoscaleRefusal` in the project's service list). It is refused also
where you added the VPA to the platform cluster by hand, and for new ceilings of a database that has autoscale on.
Before v0.17.1 it could be turned on: without the VPA the sync of the database's Application then fails on the
VerticalPodAutoscaler, every later change of the database waits behind it, and the surcharge is billed. Such a
database takes its changes again once its owner presses **Turn off autoscale** on its page (`enabled: false`). Every
change that waited, such as a new size, then takes effect and can restart the database. ProxCloud does not turn it off
by itself. On the platform cluster, this prints the id and the project of each database that has it on:

```bash
kubectl get applications.argoproj.io -A -l proxcloud.io/project -o jsonpath='{range .items[?(@.spec.source.helm.valuesObject.autoscale.enabled==true)]}{.metadata.name}{"\t"}{.metadata.labels.proxcloud\.io/project}{"\n"}{end}'
```

Design: **the VPA is the brain, ProxCloud is the hand**. The chart renders a
VerticalPodAutoscaler in `updateMode: Off` (recommendation only — a VPA that evicts database
pods on its own schedule is a data-safety hazard); each sync cycle ProxCloud reads the
recommendation, clamps it into the customer's ceilings and applies it through the SAME values
patch RESIZE uses, so the operator performs its own safe rolling change. Disk rides the same
tick: when any of the database's PVCs passes 80% full (kubelet volume-stats via the provider's
Prometheus metrics config), the volume grows 20% (grow-only), up to `maxStorageGiB`. The size is billed, so for every
engine the tick first reads the volume claim of each instance. It stores no larger size while one of them has less than the size
stored before, for example because the storage class does not allow expansion or a quota refuses it, and none while a claim
is missing or cannot be read, which the log of the sync says. The provider's credential needs `get` on volume claims for
this ([rbac.yaml](../deploy/dbaas-cluster/rbac.yaml)); without it the disk does not grow by itself. A postgresql or ferretdb database
whose [disk is full](#when-the-disk-is-full) already is grown too. A mysql database grows from
[chart 0.6.4](#a-larger-disk-for-mysql) on.
`maxCpu` and `maxMemoryGiB` are whole numbers from 1, `maxStorageGiB` from 0 (0 turns the disk leg
off), each up to the provider's limit (by default 32, 128 and 2048); outside that the answer is a
`400` such as `maxStorageGiB must be a whole number from 0 to 2048`. A ceiling set before the
provider's limit was lowered stays stored, and the tick stops at the limit.

Scale-UP only by design — automatic shrink flaps and is where databases lose caches; scaling
down stays a deliberate customer RESIZE. Billing: the scaled-to size bills through the normal
declared-size totals (the tick raises the declared values), plus a flat surcharge
(`autoscale_enabled`, $0.0137/h ≈ $10/mo per database) while enabled. Prerequisites on the DB
cluster: the VPA recommender, and Prometheus metrics config on the provider for the disk leg —
see `deploy/dbaas-cluster/README.md`.

## Planned restarts

**A planned restart of a postgresql or ferretdb database closes open connections after 5 seconds.** That holds for a
restart asked for, turning backups on, a new size and a setting that needs a restart. The
database chart sets it from 0.6.1 on (`smartShutdownTimeout: 5`); it is no setting. PostgreSQL first shuts down in
*smart* mode, which refuses new connections and waits for the open ones, and a pooled connection never ends by itself.
After the 5 seconds it shuts down in *fast* mode: open transactions roll back, and nothing that was committed is lost. *Immediate*
mode is not used here.

How long a database of one instance takes no connection, measured with clients connected (PostgreSQL 18, a one-node test
cluster with the images on the node; a real volume adds the time it needs to detach and attach):

| What | 5 seconds | CloudNativePG's default, 180 seconds |
|---|---|---|
| Backups turned on | 20 to 31 s; 48 s the first time on a node, which pulls the sidecar's image | 209 s |
| The operator moves to a new version, without in-place updates (before v0.17) | 21 s | 200 s |
| Restart from the console | 24 s | not measured |

**A move of the operator restarts no database** from v0.17 on: it replaces its instance manager inside the running pods
([A database operator move](managed-services.md#a-database-operator-move)).

**With several instances** the replicas restart first. From chart 0.6.2 on the old primary then shuts down and an updated
replica takes over: nobody can write in between, 4 to 9 seconds in a test, and up to 14 with backups. On an older chart the
primary restarts in place, as with one instance: 19 seconds or more without writes in the test. The platform upgrade to this
release sets the switchover on a database that has several instances then. One that gets them later has it from its new chart
([`SCALE_REPLICAS`](#several-instances-on-a-small-site)).
Turning backups on restarts it in place on every chart.

**When the platform or a machine restarts** ([more](managed-services.md#when-a-machine-or-a-proxmox-node-stops)):

| | One instance | Several instances |
|---|---|---|
| Upgrade of a managed-services platform from 0.16.x | No restart. No write on a new connection failed on test sites (PostgreSQL) | The same |
| An upgrade that replaces the machines | Away: 75 seconds on a one-node site, 4 minutes 8 seconds on a lab | An instance on another machine takes over; not measured |
| The machine that runs it stops | Away until the machine is back, and up to 90 seconds more, when its volume is on that Proxmox node | An instance on another machine takes over: 66 to 74 seconds without writes on a test site when the primary's machine lost its power |
| The only Proxmox node, or the only `dbaas` machine, stops | Away until it is back | The same |

To get several instances use `SCALE_REPLICAS`, **Scale replicas** in the console
([what it does to the instance that runs](#several-instances-on-a-small-site)). The database's page recommends it while the database
has one instance and the engine offers more.

**An application must reconnect**, and should try again for a minute.

**A database on an older chart has the 180 seconds** until one of these gives it the 5. The first two do not restart it,
and the third restarts it once with the 5 seconds already in place:

- the upgrade of a managed-services platform to this release, which sets the field on every postgresql and ferretdb
  database before its first wave ([A database operator move](managed-services.md#a-database-operator-move)); the
  installer's stage 50 does the same;
- `bump-chart` onto 0.6.1 or later ([below](#chart-pin--platform-update));
- turning backups on, on the platform's store, when the provider's chart is 0.6.1 or later.

The database's row carries the live value as `database.shutdown_wait_seconds` (postgresql and ferretdb; absent while it
cannot be read), and the console's dialogs state it. They say 180 when it is absent. In the same way
`database.replicas_ready` is how many instances are ready, beside `database.replicas`, the number asked for. While it is
lower, the database's page shows "1 of 3 ready" and keeps reading.

By hand, for one database: `kubectl -n pc-db-<project> patch clusters.postgresql.cnpg.io <id> --type merge -p
'{"spec":{"smartShutdownTimeout":5}}'` (`<id>-pg` for ferretdb). ArgoCD leaves it, because the older chart does not name
the field.

The other engines do not wait for open connections. With an idle session and a running query, a plain container of the
image stopped in 0.3 s (mariadb), 3.8 s (mysql) and 0.3 s (valkey).

## Silent connections

A connection on which nothing is sent does not notice that the other end is gone. From chart 0.6.3 the database's side
asks after 60 silent seconds, and closes the connection when three questions, 10 seconds apart, get no answer: 90 seconds
in all (TCP keepalive).

- **postgresql and ferretdb:** `tcp_keepalives_idle`, `tcp_keepalives_interval` and `tcp_keepalives_count` on the
  `Cluster`. The kernel's default was over two hours. PostgreSQL reloads them: no restart, and open connections get them
  too. A running database gets them with `bump-chart`, or from the upgrade of a managed-services platform, which writes
  them where the `Cluster` names none. For ferretdb this is the connection between the FerretDB front end and its
  PostgreSQL. An application talks to the front end, where nothing changes.
- **mariadb:** the HAProxy in front probes the client and the server. When the server's machine is gone, the proxy closes
  the client's connection too, where a silent one stayed open for up to 8 hours. A running database gets it with
  `bump-chart`, which replaces the proxies, as every bump does, and so ends the open connections once.

**The client needs a keepalive of its own as well.** When the machine that holds the client's connection loses its power,
or the address moves to a machine that does not know the connection, nobody is left to tell the client. For libpq that is
`keepalives_idle=60 keepalives_interval=10 keepalives_count=3` in the connection string; most other drivers and pools have
the same. Not measured on a lab.

On a database cluster you run yourself, bump postgresql and ferretdb databases to 0.6.4 before a later chart that changes
the PostgreSQL image: with several instances CloudNativePG refuses a new image and new parameters in one change. A database with several
instances on a chart before 0.5.1, which named older images, meets that already on the way there: ArgoCD's sync fails
and nothing changes. Set the parameters on its `Cluster` before the bump, which restarts nothing, with 256 times the GiB
of its storage as the [limit of the log](#when-the-disk-is-full) (here 20 GiB; 512MB at least; leave it out for 0.6.3, and for a database without backups): `kubectl -n pc-db-<project> patch clusters.postgresql.cnpg.io <id> --type merge -p
'{"spec":{"postgresql":{"parameters":{"tcp_keepalives_idle":"60","tcp_keepalives_interval":"10","tcp_keepalives_count":"3","max_slot_wal_keep_size":"5120MB"}}}}'`
(`<id>-pg` for ferretdb). ArgoCD leaves them. The upgrade of a managed-services platform does this by itself. If such a
database got more storage after that, set the limit again before the bump.

## Chart pin / platform update

From chart 0.6.0 a new PostgreSQL database runs an image on Debian 13. An existing one keeps its image when it takes the
chart, until its owner updates the system image ([managed-postgresql-version-baseline.md](managed-postgresql-version-baseline.md)).

On a site of the installer, `make services` and then `make upgrade` move a provider that the installer registered with a chart before 0.6.0
to the chart of the release. `make services` puts that chart into the site's registry; without it `make upgrade` leaves the provider as it is and says so.
On a provider you registered yourself, or with a `services.chart_repo` of your own, set the version by hand.

Databases keep their chart pin when the provider's `chartVersion` moves. Operator override:
`GET /api/v1/admin/service/{id}/db-clusters` lists pins; `POST .../db-clusters/bump-chart`
(all) or `POST .../db-clusters/{clusterId}/bump-chart` (one) re-pins onto the provider's
current version, which must be one exact version (`0.6.3`, not `0.6.x`). An older chart than the database has is refused
(`409`; `bump-chart` for all lists it under `errors`). A database whose own pin is a range counts as on the version ArgoCD
resolved it to, and is refused while ArgoCD names none. A MariaDB database with several instances goes to 0.7.0 or later only
from 0.6.2, 0.6.3 or 0.6.4, once that one is fully applied and all its instances are ready and without a replication error ([why](#actions-a-database-does-not-take-now)).
To stop a new chart, put the provider's pin back, and the databases that have it already keep it (a managed-services platform that sells
MariaDB refuses a pin before 0.7.0: take it off sale first). Three actions of a customer move a database too: turning backups on, on the platform's
store, and [more instances](#several-instances-on-a-small-site), both for postgresql and ferretdb, and
[**Update system image**](managed-postgresql-version-baseline.md#update-in-place-the-owner) for postgresql.

A managed-services platform on a BOM that pins chart 0.8.0 or later gives it to new databases, and offers
[query statistics](#postgresql-extension-runtime-matrix) and [MariaDB plugins](#mariadb-startup-plugins) with it. The platform upgrade moves no
existing database: use `bump-chart`, one database at a time or all. From 0.7.3 to 0.8.0, with no option switched on:

- **MariaDB:** the proxies are replaced, for HAProxy 3.0.35. Every open connection through them is closed once, so clients must
  reconnect. The database instances do not restart.
- **MySQL:** the load balancer finds its proxies, and the backup jobs reach the instances.
- **Every other engine:** the objects change in the label `helm.sh/chart` alone.

The platform BOM pins 0.8.2 after `0.20.0-rc.1`. From 0.8.0 or 0.8.1 to it no instance restarts. The proxies of a MariaDB are replaced, as by every
change of its chart, and open connections close once. What the databases get:

- **From 0.8.1:** a backup taken by hand of a PostgreSQL, FerretDB or MySQL database stays in the list when the next one is taken.
- **From 0.8.2:** a PostgreSQL or FerretDB database that loses its backup schedule keeps its scheduled backups in the list, and the
  ports that the pods of a Kafka or OpenSearch database use among themselves are closed to every other pod.

For 0.8.0 and 0.8.1 this is what the published charts render, compared with Helm. The move was not tried on a live site.

From chart 0.5.2 a PostgreSQL (or FerretDB) database of one instance has no PodDisruptionBudget
(`enablePDB: false` on its CloudNativePG Cluster). With the budget, a drain of the database's node
waited without limit, because the budget of a single instance allows no eviction; that blocks
every replacement of the node. Without it the drain evicts the pod and the database restarts on
another node of the group: it is down for that restart. Databases of more than one instance keep
their budget. The platform BOM names the chart version (`tenantCharts.database` in
`deploy/platform/platform-bom.yaml`, or `GET /api/v1/admin/platform/bom` on a running portal):
a managed-services platform installed from this release
registers its database provider with it, and an upgrade to this BOM writes it on the provider. An
existing database takes the change with `bump-chart`, once the provider pins
0.5.2 or later; until then it keeps its budget. On CloudNativePG 1.30.1 the bump of a database of
one instance from 0.5.1 to 0.5.2 removed its budget without restarting it (one production site,
2026-11-20: the same pod and postmaster start, no failed connection).

From chart 0.6.1 a planned restart of a postgresql or ferretdb database is short
([Planned restarts](#planned-restarts)) and its first backup waits until the database is healthy. The bump itself
restarted no PostgreSQL database (test cluster, from 0.5.3). Such a sync waits for the database, and ArgoCD reads no
newer values while a sync waits: so when a database is changed, the portal ends the sync that still runs, and a size
that fits reaches a database that is down because its size did not. A delete ends that sync too: ArgoCD deletes nothing
while a sync runs.

An upgrade of a managed-services platform that replaces the platform cluster's machines checks
this before it starts: its plan lists every PodDisruptionBudget on the platform cluster that
allows no disruption (`drain_blocked`, with namespace and name, the customer's name of the database and
the project), and the replacement is refused
until none is left. For a database that is the bump above
([managed-services.md](managed-services.md#the-platform-clusters-machines)). The database is then
down while its machine is replaced; take a backup of it first.

## Connection secrets (contract, pinned by TestConnectionSecretContract)

| Engine | Secret | Exposed account |
|---|---|---|
| postgresql | `<id>-superuser` (CNPG-minted; `<id>-app` for databases created without superuser access) | `postgres` role, `username`/`password` keys, database `app` |
| ferretdb | `<id>-pg-app` (CNPG backend `<id>-pg`) | same keys, Mongo wire |
| mysql | `<id>-secrets` (operator-minted) | `root` under key `root` (PS has no declarative app users) |
| mariadb | `<id>-auth` (**ProxCloud-provisioned**) | user `app`, database `app` |
| valkey | `<id>-auth` (**ProxCloud-provisioned**) | ACL user `default` |
| opensearch | `<id>-admin-password` (operator-minted, default securityconfig) | `username`/`password` keys |
| kafka | `<id>-auth` (**ProxCloud-provisioned**, KafkaUser BYO-password) | SASL user `<id>-app`, SCRAM-SHA-512 |

A MariaDB database also has `<id>-root`, the password that the operator signs in with. Nobody is shown it. From v0.18.0 ProxCloud
writes it at create; before, the operator made it. A new password of `app` or of a customer's user works within about a
minute, because ProxCloud labels these secrets for the operator (`k8s.mariadb.com/watch`). On a database from before v0.18.0
the label comes with the next reset; until v0.18.0 a new password could take up to 11 hours, and the old one worked until then.

The ProxCloud-provisioned secrets live OUTSIDE the Application on purpose: a chart-generated
password would re-roll on every ArgoCD render, and values must never carry secrets (the
Application CR is readable by anyone with argocd read).

## Troubleshooting

- **Endpoint stuck pending** — `kubectl -n pc-<project> get svc <id>-lb`; empty
  `EXTERNAL-IP` → MetalLB (events on the Service; an exhausted or misnamed
  `config.database.lbAddressPool` parks the Service `<pending>`).
- **Database stays PROGRESSING with "Waiting for room on the database nodes"** — a pod of the
  database cannot be scheduled: no database node has the CPU or memory its size asks for
  (requests equal limits, at least 1 CPU). A create is not refused for it; the database's row
  carries the scheduler's sentence in `database.status_message` (the tenant's database page
  shows it under the status), for example `0/4 nodes are available: 1 Insufficient cpu, ...`.
  The pod starts by itself once a node it can run on has room. A group of a fixed size needs you:
  delete or shrink another database, or add a machine. A group that
  [autoscales](managed-services.md#node-autoscaling) may be adding a machine already, or may be unable to: it is at its
  maximum, or at its share of it on the one Proxmox node this instance needs (the maximum is split evenly over the nodes).
  The portal's token may not read which, so the text names both. The autoscaler writes it on the pod
  (`kubectl -n pc-db-<project> describe pod <pod>`): `TriggeredScaleUp` means that a machine is on its way,
  `NotTriggerScaleUp` that none comes, with the reason; then raise the group's maximum. The field is
  absent while every pod has a node and once the database is READY. Nothing counts the room before a create.
  When it names an instance of a MariaDB database that ran before, a proxy can have its room:
  [what to do](#a-mariadb-replica-that-waits-for-room).
- **Replica pod Pending** — the zone anti-affinity is a hard rule; fewer zones than
  `instances` leaves the surplus pod unschedulable. Add a zone, lower the replica count or set
  `config.database.scheduling.zoneKey` to a key the nodes do vary on; from chart 0.6.2 `antiAffinity: preferred`
  makes the rule a soft one.
- **MariaDB with several instances: a replica is `Pending` with `Insufficient memory`** — a proxy can have its room, above all on a
  chart before 0.7.3: [what to do](#a-mariadb-replica-that-waits-for-room).
- **MariaDB with several instances: the HAProxy pods are missing or keep their old configuration (chart 0.6.2 or later)** —
  they are applied after the database's users, databases and grants. One of those that is not Ready stops the sync before
  them: `kubectl -n pc-db-<project> get users.k8s.mariadb.com,databases.k8s.mariadb.com,grants.k8s.mariadb.com`.
- **"The disk is full"** — [grow the storage](#when-the-disk-is-full). If the row still says so after some minutes, look at
  the claims (`kubectl -n pc-db-<project> get pvc -l cnpg.io/cluster=<id>`, `<id>-pg` for ferretdb): `CAPACITY` below the
  new size means that the storage has not enlarged the volume; the claim's events say why.
- **Database shows PROGRESSING with sync `OutOfSync` and backups on (postgresql)** — the
  `barmancloud.cnpg.io` `ObjectStore` CRD is missing: install `plugin-barman-cloud`.
- **Database shows PROGRESSING with sync `Unknown` and no address** — ArgoCD cannot load the chart, so nothing was
  created, and `status_message` tells the customer that the platform tries again. The reason is in the Application's
  `status.conditions` (`ComparisonError`): mostly the chart registry does not answer or the pinned version is not in it.
- **Application Degraded on first create (ferretdb)** — frontend crash-loops until the CNPG
  backend accepts connections; the startup probe absorbs the normal window.
- **A backup was asked for and the history does not show it (postgresql, ferretdb, chart 0.6.1 or later)** — backups
  are applied once the database is healthy. Look at the database's own status first; the backup follows by itself.
- **A restart took over three minutes** — the database still has the 180 seconds: `kubectl -n pc-db-<project> get
  clusters.postgresql.cnpg.io <id> -o jsonpath='{.spec.smartShutdownTimeout}'` ([Planned restarts](#planned-restarts)).
- **A deleted database's Application stays with a `deletionTimestamp`** — ArgoCD deletes nothing while a sync runs
  (`status.operationState.phase` is `Running`), and a sync that waits for an unhealthy database does not end by itself. The
  portal ends it at the delete, and every sweep tries again, from 30 minutes after the database was created. When no sync runs, the
  database is not ready or still has clients, and the portal may not delete its object
  ([what to do](#a-deleted-database-that-goes-on-running)).
- **`database cleanup does not match its archive`** at each sweep — the portal's database was restored while the delete was under way:
  [what to do](#a-deleted-database-after-a-restore-of-the-portal).
- **`not managed by proxcloud — refusing`** — the object lacks the
  `app.kubernetes.io/managed-by: proxcloud` label; pre-existing/hand-made objects are invisible
  and untouchable by design.
