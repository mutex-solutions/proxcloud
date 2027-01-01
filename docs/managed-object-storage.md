# Managed object storage

Object storage for tenants, on the managed platform: a bucket and S3 access keys per project, served over S3 at
`s3.<site domain>` through the platform's services gateway. This page says what an operator switches on, what
tenants get, the admin path, the store the platform keeps for itself, its capacity, its limits, how a site moves to
it from a release without it, and what the research read at the pinned RustFS.

**State of this page.** The store block, the certificate modes and the run path are in this build
(`internal/platformlife/objectstore_run.go`, `objectstore_tls.go`), and the shipped bill of materials declares the
store components: `objectstore` and `objectstore-internal` (the `rustfs` chart 1.0.7, pinned to its upstream
repository and index digest and listed in `deploy/platform/charts-mirror.yaml`, with the RustFS server image
`ghcr.io/rustfs/rustfs:1.0.7@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c` pinned by
`images.rustfs`) and `services-gateway` (the `proxcloud-services-gateway` chart;
`deploy/platform/platform-bom.yaml` has its version). They belong to the `objectstore` feature, so a platform whose settings do not enable `spec.objectStore` renders none of them. Nothing here has run
on a lab yet; what was verified is unit, render and runner tests only.

## What an operator enables

One block of the installation settings, `spec.objectStore`, off by default. The admin page's form sends the fields
below; `adminSources`, `caCert` and `host` exist for the API (`docs/api.md`).

| Field | Meaning |
|---|---|
| `enabled` | Switches the pair on. Both RustFS stores and the services gateway render only while it is true. |
| `mode` | Omit or use `standalone` for the existing single-pod layout. `distributed` is an API opt-in for a new pair on four independent Proxmox hosts. |
| `storageNodes` | Distributed only: exactly four distinct Proxmox host names. If the site has more than four hosts, select four. |
| `tenantSizeGiB` | Size of each tenant-store data claim, 1 to 65536 GiB; one claim in standalone, four in distributed. Holds the customers' buckets and objects, not backups. |
| `internalCapacityGiB` | Size of each internal-store data claim, 1 to 65536 GiB, explicit (no default); one claim in standalone, four in distributed. Holds the platform's own buckets. |
| `storageProfile` | `std` only. The claims are on the platform cluster's `std` StorageClass, checked against the boot storage (ext4, WaitForFirstConsumer, Delete, expansion). |
| `gatewayIP` | The IPv4 address of the gateway, from the platform's MetalLB pool, held by nothing else: it cannot be changed once a run built the stores. A save refuses ArgoCD's and sandbox-proxy's address. The Check row `object-store-address` fails while another LoadBalancer Service of the platform cluster has it, and a run stops before it creates the stores. The tenant frontend (443) and the admin frontend (9443, 9444) share it. |
| `tlsSecretRef` | Optional name of the gateway's TLS Secret; empty uses the fixed `s3-gateway-tls`. Never a store's `-root` Secret. |
| `host` | `s3.<site domain>`, path-style. DNS must point it at `gatewayIP`, both for tenants and for the portal: the portal calls the admin ports by this name (`https://s3.<site>:9443` and `:9444`), so the resolver of the host that runs the ProxCloud API must answer it too. |
| `pathStyle` | Must be `true` in this release. |
| `adminSources` | CIDRs that may reach the admin ports 9443 and 9444; empty = `spec.seed.apiSources`. Refused when malformed or when they overlap the tenant pool, a sandbox network or a public network. |
| `caCert` | Optional PEM bundle the portal verifies the gateway certificate against when it is not from a public CA (written to the `rustfs` provider row as `config.caCert`). |
| `tls` | The gateway's certificate source: `mode`, and `acmeEmail` for the ACME mode (below). |
| `pagesWithoutCookies` | `true`: a web page opened from a bucket runs without cookies ([below](#pages-from-buckets)). Absent is off. The form has it on for a new pair. Needs gateway chart 0.4.0 or newer in the platform's release; a save is refused without it. |
| `meterEventHeader` | API opt-in, default off. Include `X-ProxCloud-S3-Event-Id` on eligible successful tenant bucket responses for [independent observation](s3-verified-periods.md#prepare-a-draft-from-two-site-archives). Requires gateway chart 0.5.4 or newer in the platform's release, as `0.20.0-rc.1` pins it; a save is refused without it. No charge or measurement is enabled by the header. |

When you enable object storage or change its settings, the API checks the claim sizes, storage profile and gateway
settings before saving. In particular, `spec.objectStore.host` must be `s3.<site domain>` in lower case, such as
`s3.example.org`. An otherwise valid API `PUT` that edits other fields or only `tls`, `pagesWithoutCookies` and `meterEventHeader` can
retain invalid claim or gateway settings from an earlier release. The console may block submission
when editing TLS on such a block. New applies stop at validation ([Upgrade](#upgrade)).

**Before a run built the stores** the saved block is only a setting: a save may change every field, switch it off with
`{"enabled": false}`, or take it back by leaving `spec.objectStore` out, without an approval, and enable it again
later. It counts as built once anything shows that a run built a store, or may have: a claim journal (even an empty
one), a store component or volume in the status, `status.storeBootstrapDone`, `status.objectStore`, the object storage
provider of an installed platform, or the stores' root credentials, which a run seals when it reaches the stage that creates
the stores (`workload-platform`). The installation then answers what holds the block in `objectStoreHeldBy`. Only a Remove
takes the root credentials away, so a run that was refused at the claims also keeps the block: repair the cause and apply.
After a completed Remove, the retained provider alone does not lock the settings, even if the next apply fails before it begins the stores.

**A built block keeps its settings**: a save may change only `tls`, `pagesWithoutCookies` and `meterEventHeader`, and every other diff answers `409
object_store_preserved` with what holds it. So does a save that leaves the block out: send the block as you read it.
Sizes cannot be changed or shrunk on a built pair. For standalone, switching the block off is a
separate, approved step, and so is a Remove of the installation: the API takes `deleteData: "delete the data"` after the operator's own backup
([managed-services.md](managed-services.md#optional-stateful-components-feature-selection-and-the-delete-data-approval)).

## Distributed RustFS on four hosts

Set `spec.objectStore.mode: distributed` and select `storageNodes` in the installation API before the first apply
that builds the pair. Use the normal gateway configuration. For example (replace host names, IP and domain):

```json
{
  "enabled": true,
  "mode": "distributed",
  "storageNodes": ["pve1", "pve2", "pve3", "pve4"],
  "tenantSizeGiB": 100,
  "internalCapacityGiB": 50,
  "storageProfile": "std",
  "gatewayIP": "192.0.2.40",
  "host": "s3.example.org",
  "pathStyle": true
}
```

- Select four **physical** hosts on the same platform bridge, with independent local disks. Four Kubernetes VMs
  on one Proxmox host, shared storage and nested hosts backed by the same physical disk do not meet this requirement.
  The run verifies the four host names and the `std` class against a non-shared `lvmthin`, `lvm` or `zfspool` boot
  store on each; the operator must confirm independent power, disks and failure domains. On Ceph, use RGW instead.
- Each host gets one fixed, tainted `storage` worker (2 vCPUs, 8 GiB RAM, 20 GiB boot disk). Allow one more IP
  per worker for rollouts, plus space for both data drives and 15% headroom on the host's boot store. The two
  stores each run a four-member StatefulSet with one `std` claim per pod and required anti-affinity on the
  physical-host zone; a stable headless Service is for peers, while the gateway and platform backups keep using
  their existing private Service addresses. The tenant and internal stores have separate data and credentials.
- The sizes are **per drive**, not usable S3 capacity. The four drives form one erasure set per store with two
  parity shards for STANDARD. Neither parity nor a one-pod disruption budget is a backup or a guarantee of
  site availability. Keep a verified copy outside the site. No automated off-site copy is installed.
- There is **no in-place conversion**, rescale, PVC resize, storage-host change or automated decommission. An
  existing standalone pair (including a partially built one) cannot switch modes, even with `deleteData`. Plan a
  separate destination and an explicit S3-level migration: inventory objects and versions, copy, compare counts
  and checksums, verify required bucket policies and retention, quiesce writers, and only then switch clients.
  Retain the old store and its backups until rollback is no longer needed. Never point the new StatefulSet at
  old claims or edit them to force adoption. Once a distributed run records its operation, automated switch-off
  is refused, even with approval. Remove is refused too once a run has reached the internal store
  (`status.storeBootstrapDone`); arrange a separate backup and decommission plan.
- **Removing a first install that failed.** While no run has reached the internal store, a Remove with
  `deleteData: "delete the data"` goes on if the platform cluster answers and no volume exists for a claim in either
  store namespace (`kubectl get pv`, column `CLAIM`). Claims that have no volume yet do not block it. If volumes
  exist and you accept losing them, first delete the two store Applications on the seed (**Download seed kubeconfig**),
  then their StatefulSets and claims on the platform cluster, wait until the volumes are gone, and start the Remove again. The Remove is
  refused while the platform cluster does not answer or the seed VM is gone.
- Updating the portal alone does not change the running topology. Keep a portal build that understands
  distributed mode; do not apply with an older portal. The deployed chart and image pins are unchanged.
  Before a reapply, `object-store-claims` checks the live PVC/PV bindings against the recorded store operation.
  Before a store is recorded as installed, a run waits for claims that are still being bound. Once it is, all four
  claims must be bound to distinct configured local hosts. A claim that is absent or unbound at the time of the
  apply, a conflicting binding or a mismatched failure domain stops it. Restore or recover the original storage
  first. A claim that was deleted and created again with a new empty volume on a configured host is **not**
  detected. The check does not authenticate disk contents or stop changes made directly to Kubernetes outside the platform run.
  Before a future pin change, check upstream format compatibility, take and verify an independent backup,
  confirm all eight pods and drives are healthy, and watch the first pod rejoin before proceeding. Do not
  roll back an on-disk format change unless the upstream release documents it. Host-loss, recovery with a
  replacement disk, checksum continuity and live upgrade behavior still need a four-host drill.

This opt-in is for the portal-managed Kubernetes path. The Ansible installer still uses its existing
single-VM, TrueNAS app or external store paths; it will not migrate any of those installations.

## The gateway certificate

The gateway serves TLS for the exact host `s3.<site domain>`, also as SNI; a certificate must cover that host,
not a bare site domain. `spec.objectStore.tls.mode` picks where it comes from:

- **`internal`** (default; absent or empty mode is internal): the platform mints its own CA (`s3-ca`, ten years) and
  a serving certificate for `s3.<site>`; the CA certificate is exposed in `status.objectStore.tlsCa`/`tlsCaSum`
  and downloadable at `GET /api/v1/admin/platform/installations/{id}/object-store-ca`. Every client of
  `https://s3.<site>` must trust that CA in this mode: tenants' SDKs from the downloaded file, and the portal's
  own admin calls from `spec.objectStore.caCert` (or the installation's CA, which the portal holds). Returning
  to `internal` after another mode mints a new CA, and clients that pinned the old one must import the new one.
- **`upload`**: the operator uploads a certificate and key under Certificates (`PUT
  …/installations/{id}/certificates/s3-gateway`). The first certificate must name `s3.<site>` itself (or a
  wildcard `*.<site>` that covers it), be in date, and not be a CA. Leaving `upload` keeps the stored certificate.
  Only an apply in `upload` mode needs it to be in date. A trusted certificate needs a chain a client
  verifies against its own roots (or an explicitly trusted intermediate); the gateway does not serve a root of
  its own in this mode.
- **`acme-dns-cloudflare`**: Let's Encrypt by DNS-01 through the platform's cert-manager. The operator gives the
  ACME account's contact email (`tls.acmeEmail`) and a Cloudflare API token through `PUT …/store-acme-token`
  (write-only, sealed). The site's public DNS must carry the Cloudflare zone and `s3.<site>` must point at
  `gatewayIP`; DNS-01 works on a private address with no port 80, because Let's Encrypt only reads the TXT record
  through the token. A trusted certificate here needs a public DNS name inside a Cloudflare zone the token may
  edit; `acme-http` is refused.
- **`issuer`** (gateway chart 0.5.0 or newer): select an existing cert-manager `ClusterIssuer` on the platform cluster
  or an `Issuer` in `platform-edge`. For example, set `tls` to `{"mode":"issuer","issuerRef":{"kind":"ClusterIssuer","name":"site"}}`.
  cert-manager handles issuance and renewal. Keep its credentials in the cluster, separate from the gateway's
  Secrets. The chart creates `Certificate s3-gateway`, not an Issuer. Choose a chain the portal and clients already
  trust: after the stores are built you cannot change `spec.objectStore.caCert`.

A switch from Cloudflare to `issuer` changes the Certificate's reference in place. From `upload`, cert-manager
can report Ready for the uploaded certificate. The run requests issuance in that case and waits for the first
issued revision. In both cases the run leaves the serving Secret in place and waits for the current Certificate
generation to be Ready. Check the chain at the endpoint before retiring the old credentials. Before going back
to a release without `issuer`, switch to a mode it supports, apply and check the endpoint first.

The platform refuses a direct switch between `internal` and `issuer` on a running gateway. The gateway could
reload its certificate before the portal trusts the new CA, interrupting S3 requests. For other changes to `tls`,
the gateway reloads its certificate in place. The Check
reports `object-store-tls` (mode and state) and, only for Cloudflare, `object-store-tls-acme` (a DNS-01 failure's
reason) ([managed-services.md](managed-services.md#optional-stateful-components-feature-selection-and-the-delete-data-approval)).

## Pages from buckets

The buckets of all customers are on one host, `s3.<site>`, below the site's own domain. A browser takes everything below
that domain for one site. So a web page in a customer's bucket can plant a cookie for the whole domain, and it is then
sent to the consoles' sign-in service too: the visitor ends up signed in to somebody else's account, or cannot sign in
until the cookie is deleted. It is also sent every cookie that another service of yours set for the whole domain.

With `pagesWithoutCookies` on, the gateway puts `Content-Security-Policy: sandbox allow-scripts allow-forms allow-popups
allow-downloads` on every answer to customers, in place of a policy the store sent. A browser gives such a page no
cookies, no local storage and no access to other pages of the host. The header does not depend on the type the file
claims, because the uploader and a signed link (`response-content-type`) choose the type. Two answers go without it: one
whose only type is exactly `application/pdf`, because some browsers would not show the PDF, and a `304 Not Modified`
without a type, because the browser would put the header on the copy it has, which can be a PDF. The admin ports 9443 and
9444 do not change.

- **What does not change:** clients and SDKs, uploads, downloads, signed links, images, scripts and PDFs.
- **What does:** a website that a customer serves from a bucket, through his own CDN or domain as well. It has no cookies
  and no local storage, and its own files count as another site's. Tell your customers before you switch it on for
  stores that run. A CDN can take the header away on the customer's own domain, where it protects nothing of yours.
- **Who has it:** the form switches it on for a new pair. A pair that runs keeps answering as before, after an update as
  well, until you tick **Pages from buckets run without cookies** in step 1 of **Managed services**, save and apply. The
  plan shows it as `object-store-pages`; the apply replaces the two gateway pods one after the other. After a run that
  ended before the gateway had settled, the row says `not known` until an apply gets the gateway through. The setting
  needs a platform release with gateway chart 0.4.0 or newer, the first being 0.18.0, and the save is refused on one with an older chart or with none.
- **What is left:** pages on customers' servers, functions and sandboxes below the site's domain can still plant cookies,
  and what a page left in a browser before the switch (a cached copy, a service worker) keeps its old rights until the
  site data of `s3.<site>` is deleted there. The consoles keep no session in a cookie, and ask when the account is not the
  one that signed in last in this browser.

## What tenants get

The run registers a `rustfs` object-store provider named `<installation> Object Storage`, with `s3Endpoint`
`https://s3.<site>` and `adminApiUrl` `https://s3.<site>:9443`, and attaches it to projects per
`spec.tenants.attach`, also when object storage is enabled on a platform that already runs. The choice is applied to
this provider once and recorded apart (`status.objectStoreAttach`), so the other providers are not attached again. The provider's
`config.region` is `us-east-1`, the region S3 requests are signed with. Its place, and the switch `object-store` on the
**Sync and metering** tab, are under the region key of the Proxmox provider (`config.regions`, `config.services`).
To stop new buckets without losing usage updates, use [New resources](cloud-integration.md#stop-new-orders).

- **Endpoint**: `https://s3.<site>` (or `<gatewayIP>` where DNS is local). **Path-style only** in this release:
  `https://s3.<site>/<bucket>/<key>`. Working settings for the AWS CLI, boto3 and rclone are in the customer guide
  (`web/client/src/docs/content/guides/object-storage.md`); [Clients](#clients) says what was tested. Virtual-host
  style (`<bucket>.s3.<site>`) is not offered: it needs a wildcard DNS record and certificate for `*.s3.<site>`, which research left for later.
- **Buckets**: created and deleted on the console's page or through the API and MCP
  (`list_buckets`, `create_bucket`, `delete_bucket`); each belongs to one project's policy. The project policy
  denies `s3:CreateBucket` and `s3:DeleteBucket`.
- **Keys**: per project an IAM user with a generated key pair; extra keys are users with no identity policy,
  granted only by a bucket policy; rotation gives a new secret with the access key unchanged (`create_s3_key`
  makes a key, `list_s3_keys` lists the extra keys without their secrets, `delete_s3_key` deletes one). The tenant store's root key is never given to a tenant.
- **Public access**: the portal reads the whole bucket policy, also statements a customer wrote with an S3 client, and shows
  the bucket as private, public (read, list, write) or "Custom policy, may be public". Before v0.20.0 it looked for its own
  statement only: a bucket opened by a customer's own policy was shown as private, and "make private" left it open. **Look once at
  the buckets that have a policy of their own**, or ask your customers to: open the bucket in the console. Making it private
  removes every statement that gives something without a key and keeps grants to keys and every `Deny`. RustFS 1.0.7 lets nobody
  in by a bucket or object ACL, so the policy decides alone. No setting forbids public buckets on a site: a customer who can
  manage a bucket can publish it, in the console or by policy. See [the API](api.md#who-can-use-a-bucket-without-a-key).
- **Object Lock**: chosen when a bucket is created, with `GOVERNANCE` retention. A customer's delete of a bucket is refused
  while anything is in it. See [the end of a project](#locked-objects-at-the-end-of-a-project).
- **Quotas**: a project quota (sum of bucket quotas, enforced by the API) and a per-bucket HARD quota, bytes only
  (objects are not counted). An upload over the quota answers `409` in the console and the API. The store enforces a bucket quota fail-open for a few seconds after a bucket is
  created and it is never a billing guarantee; see `docs/cloud-integration.md`.
- **Usage and billing**: the services sync runs every 15 minutes and reads the size of every bucket. A run can fail or
  end at its time limit, and the store's usage scanner is delayed ([how long](#how-long-a-count-takes)); until a size is read the last one stays. The sync
  does not write to the store: the name of a bucket deleted past the portal stays in the project's policy until a bucket
  of that name is created through the portal. One made by hand with the root key before that is open to this project. A bucket
  bills on `size_gb` (used, rounded up to whole GB) at 0.0000274 per GB-hour (0.02 per GB-month), storage only.
  After a restart the store can report an old count. From v0.18.1 the portal checks the count against the store's start time
  before [using it for billing](cloud-integration.md#sizes-after-a-restart-of-a-rustfs-store).
  On a platform release before 0.18.0 [the sizes can be wrong, and far too small](#the-size-of-a-large-bucket).

### Locked objects at the end of a project

The project's S3 keys stop working when the deletion begins, also where it then waits for months: extra keys are deleted, and
the project's own key is replaced by one that only the platform has. During the grace time of a scheduled deletion the keys
still work, so that the customer can fetch their data.

Deleting a project deletes its buckets with everything in them. `GOVERNANCE` retention, a legal hold and a bucket policy
that denies everybody do not stop that. What protects locked objects from a mistaken project delete is the grace time of a
scheduled deletion; an immediate delete has none.

RustFS refuses to delete a bucket with Object Lock as a whole. ProxCloud then deletes its versions and delete markers in
batches of 500, ends its open multipart uploads, and deletes the bucket. A run that is cut goes on at the next one, which
starts within a minute or so. On Ceph the same happens where RGW refuses the purge, with the project's own key.

`COMPLIANCE` retention is not offered in the console or the API, but a customer can set it on an object with an S3 client.
Nobody can delete such an object before its retention ends, the operator neither. The project then stays
`DELETE_IN_PROGRESS`, and its page in the operator console shows the bucket and a date under **Cloud services** ("Not
deleted yet on ..."). There is nothing to do: the deletion goes on by itself after that date. Any other refusal of the
store is shown there too, with the store's own text; the deletion job tries again until it is solved.

### Request and egress metering preview

The services gateway chart from 0.5.3 on emits `s3_usage` records on the tenant frontend. An operator can archive raw HAProxy stdout from **both replicas** and replay an export for one specific managed RustFS provider. Use only trusted exports; do not accept uploads from customers. Strip any log-collector envelope before replay. Records contain no object key, client IP, headers or signed query parameters. Earlier gateway versions lack the required ID and timestamp and cannot be backfilled from their access logs. The BOM of `0.20.0-rc.1` pins 0.5.4, and the one after it 0.5.5; a platform gets it with its upgrade to a release that has such a pin.

#### Run s3-meter

`s3-meter` is in the `proxcloud-api` image, next to the API. It writes the portal's records, so run it from the image of the installed version and never from another one. It needs `S3_METER_POSTGRES_DSN`, the connection to the portal's primary database. In the API's container that is the value of `PROXCLOUD_DB_URL`. Define this function in Bash for the installation you have; the commands of this page and of [Verified S3 periods](s3-verified-periods.md) then work as they are written, except `collect` and `draft`, which read files and are started with `docker run` (below).

```sh
# Kubernetes
s3-meter() {
  kubectl -n proxcloud exec -i deploy/proxcloud-api -c api -- \
    sh -c 'export S3_METER_POSTGRES_DSN="$PROXCLOUD_DB_URL"; exec s3-meter "$@"' s3-meter "$@"
}
# Docker Compose, in deploy/compose
s3-meter() {
  docker compose exec -T api \
    sh -c 'export S3_METER_POSTGRES_DSN="$PROXCLOUD_DB_URL"; exec s3-meter "$@"' s3-meter "$@"
}
```

On another host that reaches the primary, supply `S3_METER_POSTGRES_DSN` in the environment through your secret mechanism, never on the command line, and start the image's program with it. `PROXCLOUD_API_IMAGE` is the image that the API runs:

```sh
# Kubernetes
PROXCLOUD_API_IMAGE="$(kubectl -n proxcloud get deploy proxcloud-api -o jsonpath='{.spec.template.spec.containers[?(@.name=="api")].image}')"
# Docker Compose, in deploy/compose
PROXCLOUD_API_IMAGE="$(docker inspect -f '{{.Config.Image}}' "$(docker compose ps -q api)")"

docker run --rm -i -e S3_METER_POSTGRES_DSN --entrypoint s3-meter "$PROXCLOUD_API_IMAGE" report -provider PROVIDER_ID -month 2026-12
```

Replay an export and read a month (the first command creates the ledger and its index):

```sh
s3-meter replay -provider PROVIDER_ID < gateway.ndjson
s3-meter report -provider PROVIDER_ID -month 2026-12
```

Use the separate container commands below for `publish` and `collect` and in [Verified S3 periods](s3-verified-periods.md#prepare-a-draft-from-two-site-archives) for `draft`. Mount input files read-only and grant filesystem writes only to the publisher's private directories or the draft output directory. Never mount the container engine socket.

Only successful bucket-scoped requests count. Class A is PUT, POST and bucket-path GET (including lists); class B is the other eligible requests. Service-root, OPTIONS, non-2xx and the admin/internal frontends are excluded. The egress figure sums HAProxy's `%B` response bytes for successful GETs, including range responses. It is not object size or TLS wire bytes. One GB is 1,000,000,000 bytes; the report also gives the integer counter total.

The ledger deduplicates by gateway-generated event ID and uses the UTC month of request start, even for delayed input. A bucket is matched to the portal inventory generation active over the logged second, including archived generations. Events without a unique match are listed separately, not added to project totals. A malformed record or conflicting duplicate stops the replay; accepted rows up to that point are committed, and the corrected export can be replayed. `skipped` is an input count, not an estimate of missing records.

#### Continuous collection from a trusted spool

`s3-meter publish` adapts a trusted Kafka log stream to the existing `s3-meter collect` spool. Neither command installs an agent, polls pod logs, or exposes an upload endpoint. Configure a node log shipper to read container-runtime files on every node that can run the gateway. Select the installation's gateway namespace and both Deployment labels (`app.kubernetes.io/name=proxcloud-services-gateway`, `app.kubernetes.io/instance=<gateway Helm release>`), and the `haproxy` container's stdout. This follows both replicas and replacements; do not match a fixed pod name. Use trusted runtime/Kubernetes metadata, not fields asserted in a log message. Persist the shipper's file positions and outbound buffer, retain rotated input until it drains, and forward each `{"record":"s3_usage",` line unmodified as the Kafka message value. Archive the raw originals under the site's retention policy. The ledger checks the `host` on eligible events, but a hostname cannot authenticate the source.

Use a **new, dedicated Kafka topic per provider**, one partition, with no compaction or transactional writes (offsets must be contiguous from zero). Use trusted producer identities with TLS and broker ACLs, all-replica acknowledgments, and retention longer than the maximum outage and drain time. Permit only the selected log shippers to write; give the operator reader no write access. Neither the topic nor the spool accepts customer uploads. Never recreate a topic under the same name or reset offsets to skip a gap.

Run this Bash batch pass on a timer with only one instance at a time. Set `topic` to the provider's topic and `meter_dir` to a private absolute path with operator-controlled parents. Create distinct `archive` and `spool` subdirectories (`0700`) on the same durable filesystem, owned by the account running the command. Mount their common parent once: a hard link cannot cross separate bind mounts. The private kcat configuration must set the verified TLS broker connection and reader credentials. The publisher itself needs neither the network nor the database.

```bash
set -euo pipefail
publish() {
  docker run --rm -i --network none --read-only --user "$(id -u):$(id -g)" \
    --mount "type=bind,source=$meter_dir,target=/meter" \
    --entrypoint /usr/local/bin/s3-meter "$PROXCLOUD_API_IMAGE" \
    publish -topic "$topic" -archive /meter/archive -spool /meter/spool "$@"
}
next=$(publish -offset </dev/null)
kcat -F /private/s3-reader.conf -X auto.offset.reset=error \
  -C -J -e -t "$topic" -p 0 -o "$next" | publish
```

The archive keeps the exact original metering lines in private, immutable NDJSON segments. An archive filename records the topic, sequence, first offset and next offset; retain these files in place for restart, and back them up independently of the hot spool. The publisher flushes the archive before publishing each numbered spool file atomically without replacing existing data. On restart it finishes publishing the last committed archive if interrupted. A topic/partition mismatch or missing broker offset stops the publisher; restore the original input rather than resetting the cursor. A temporary `.s3-publish-*` left by an interrupted process is not a segment; remove it only after confirming the publisher is stopped and the archive is intact.

Run one collector per stable source within each provider, using the same private spool and source name across replica and publisher restarts. Run it as the operator account that can read the spool:

```sh
docker run --rm --read-only --no-healthcheck --user "$(id -u):$(id -g)" -e S3_METER_POSTGRES_DSN \
  --mount "type=bind,source=$meter_dir/spool,target=/spool,readonly" \
  --entrypoint /usr/local/bin/s3-meter "$PROXCLOUD_API_IMAGE" \
  collect -provider PROVIDER_ID -source tenant-gateway -spool /spool
```

Monitor node and shipper coverage, drops, broker lag, retention and batch failures. An offset gap shows loss after the broker assigned offsets; it cannot show a silent replica or a line lost before Kafka. Any unknown coverage leaves the period incomplete. The broker, archive and spool are copies of the same observations, not independent evidence.

The process holds a PostgreSQL advisory lock for its provider and source, and waits five seconds between empty polls. It emits JSON after each segment: source, sequence, SHA-256 of the raw file and replay counters for **that segment attempt**, not lifetime totals. The cursor lives in the portal primary keyed by provider and source. It advances only after all eligible events commit; if the process stops earlier, restart it with the same arguments. Committed IDs replay as duplicates.

On restart the collector verifies the last acknowledged file against the cursor digest. **Keep that file and every pending one in the hot spool.** Retire older acknowledged files only after independent archival. A missing or changed checkpoint file, a later segment without its predecessor, a conflicting event ID, a parse failure, or a database error stops the collector. Restore the missing original or correct the uncommitted segment from the trusted archive and restart; do not fill gaps with empty files. Earlier good rows remain in the ledger. If the cursor has already advanced, use `replay` on the original archive rather than renumbering or editing the cursor. Back up the ledger and cursors together.

#### Check the observed totals

Open the managed RustFS provider’s **Sync and metering → Gateway usage preview** and select the UTC month. It shows class A, class B and successful GET response bytes for the whole provider, then the subset without a unique owner. Do **not** add the second row to the first. Its read-only API is `GET /api/v1/admin/service/{id}/s3-usage-preview?month=YYYY-MM` (`admin:service:read`); it installs no schema. `ledgerAvailable: false` means the ledger table does not yet exist. A zero in an existing ledger means no matching observations, not proof that collection ran. For project and bucket-generation detail use `s3-meter report`.

To compare the ledger with an independently counted provider-wide UTC month, supply all three counters (example values below). Count the same successful requests, including retries that reached the gateway, using the classes above. For the third counter use an independent sum of successful GET **gateway response bytes** under HAProxy `%B` semantics, **not** application download sizes or a TLS/network counter. If you have only client payload lengths, you cannot use them to validate this byte counter.

```sh
s3-meter reconcile -provider PROVIDER_ID -month 2026-12 \
  -requests-a 41 -requests-b 73 -gateway-response-bytes 450121
```

Reconciliation reads the existing ledger and prints expected, observed and signed **observed minus expected** totals (exact integer strings), plus the unmatched subset. A counter mismatch prints the result and exits nonzero. Investigate the affected month and source archives, compare gateway timestamps to the UTC boundary, restore missing segments, replay, then repeat the comparison. Matching counters do not prove coverage or ownership; different missing and extra events can cancel out. A silent producer, logs lost before the spool, client bypass, or clock skew can leave gaps without a missing sequence. Replay, collection, reconciliation and the console preview never charge. For the separate opt-in path to an open native bill, see [Verified S3 periods](s3-verified-periods.md). Stored-size billing is unchanged.

### The size of a large bucket

**On a platform release before 0.18.0 a store stops counting once one of its buckets has several thousand folders** (it happened with
6,000 and not with 4,000, of two objects each). From then on the sizes of *all* buckets of that store, which the consoles show and bills
use, can be wrong. Each restart puts the store back to its last count, and from there it only adds what is written and takes off what is
deleted:

- **A bucket that grew is shown too small**, and it still changes. On a test site a bucket of 89,288 objects and 2.63 GB was shown with 12,463
  objects and 0.36 GB. A bucket made after the last count can stay at 0.
- **A bucket from which much was deleted can be shown too large**, up to its old size when it is empty.
- A bucket that did not change is right.

RustFS keeps its count of each bucket and reads it back for the next one. Above 1 MiB it does that through a temporary file. The pods of
the stores have a read-only root and no writable `/tmp`, so it failed each time. From platform release 0.18.0 on both stores have
`TMPDIR=/data/.rustfs.sys/tmp`: the directory on the data volume that RustFS makes at every start for unfinished writes. The temporary
files have no name there and are gone when they are closed, also after a crash.

- **To see whether a store has stopped counting**, look for this line in its log. It comes about once a minute. For the internal store the
  names are `store-internal` and `objectstore-internal`:

  ```
  kubectl -n store-tenant logs deploy/objectstore | grep 'Read-only file system (os error 30)'
  ```

  The portal cannot see it: the store marks its answers complete all the same. A store that has not restarted since its bucket grew can
  have no such line yet.
- **The upgrade of the platform to 0.18.0 repairs it.** An update of the portal alone does not, nor does an apply on an older release. Both
  stores restart once for it ([for how long](managed-services.md#what-stops-and-for-how-long)). A minute later each begins to count again.
- **The count takes minutes, and hours on a large store** ([from the release after 0.20.0-rc.1 on much less](#how-long-a-count-takes)). RustFS cuts one count after 30 minutes and goes on in a later one. On test machines,
  with flash disks, the stores' image, its default settings and a volume with this fault, the sizes of all buckets to which nothing was written meanwhile were right this long
  after the start:

  | Objects in the store | Sizes right after |
  |---|---|
  | 12,000 | 2 minutes |
  | 180,000 | 16 minutes |
  | 500,000 | 109 minutes |

  The line `Scanner cycle deadline expired` in the log of the store says that a count was cut and is still under way. It is no fault, and on a
  store of this size it comes again in later counts.
- **From v0.18.1**, when the portal can tell that the count predates the restart, it keeps the last known size until a new
  count. If a bucket changed during a count, it can use what the count found instead of the running total. When the store
  gives no date or uptime, or runs for 24 hours without a completed count, the portal can still use a stale size
  ([details](cloud-integration.md#sizes-after-a-restart-of-a-rustfs-store)).
- **An older portal** bills each hour using the last count before the restart plus writes and deletions since the restart.
  It misses changes between that count and the restart. **A bucket emptied in that interval can be billed at its old size
  for hours.** Where the store stopped counting, even a bucket emptied long ago can be affected. The next count corrects
  the size, not past charges.
- **On an older portal a busy bucket can stay wrong even after the count.** The store keeps adding to its old count until
  it counts the bucket during a pause in writes. In a test, an emptied bucket in which one object was overwritten again and
  again kept its old size until the writes stopped. A bucket beside it was right after the first count.
- **Bills use the counted size then**, from the first sync that reads it: it can be much larger, or smaller. With the built-in billing no hour
  before is billed at it, and nothing billed before is changed, also not where the size was too large. With a price by the month the running
  month is charged at a larger size, as after every growth, and a smaller one takes nothing off. A
  [separate rating service](billing.md#resources-whose-values-change) has to honor the sizes of the past that it is sent, or it bills all hours since its last
  charge at the new one. Tell customers with much data before the upgrade.
- **Quotas of buckets are not affected**: the store counts for them apart. On the same volume, with the size shown too small by half,
  uploads were refused at the quota.
- A RustFS VM of the Ansible installer does not have the fault: its root is writable.

### How long a count takes

A new bucket has no size until a whole count of the store has passed it. Until then the consoles show 0 and its hours are billed at size 0;
the count does not bill them later. So the pace of the count decides how long a new bucket costs nothing for its size.

Left to itself RustFS takes at most 100 disk operations a second on a disk that calls itself rotational, as many virtual disks do, and pauses
between them. A count takes about five operations per object, and RustFS cuts it after 30 minutes and goes on a minute later. From the
platform release after 0.20.0-rc.1 on the customers' store may use 4000 a second, which is RustFS's own figure for flash, and 64 MiB a
second, without the pauses. The value is `countIops` in the platform BOM. Requests still go first. The internal store keeps RustFS's pace:
nothing reads its sizes.

Measured on 2027-01-01 with the stores' image, 2 CPUs, a flash disk, 5 uploads and 10 downloads a second, and small objects of 4 KiB in one
bucket. The pace for a rotational disk was set by hand. Then a new bucket got 4 objects of 10 MiB:

| | RustFS's pace, rotational disk | RustFS's pace, flash | 2000 a second, no pauses | 4000 a second, no pauses |
|---|---|---|---|---|
| First count of 50,000 objects | 48 minutes | not measured | not measured | 2 minutes |
| First count of 200,000 objects | not finished after 70 minutes, about 3 hours at this pace | 22 minutes | 9 minutes | 4.5 minutes |
| New bucket right, beside 50,000 objects | not after 20 minutes | not measured | not measured | 1 minute |
| New bucket right, beside 200,000 objects | no count had ended | not after 45 minutes | 9 minutes, and 21 when it was made during a count | 4 to 5 minutes, and 7 when it was made during a count |
| CPU while it counts | 5 % of one core | 10 to 20 % | 25 to 35 % | 30 to 45 % |

- **On the flash disk requests were as fast as before**: at each pace half of the uploads of 16 KiB took less than 6 ms and half of the downloads
  less than 2 ms, but for two minutes in which the test machine was busy and all four were slower alike.
- **On a slow disk uploads take longer while the store counts.** With the disk held to 300 reads and 300 writes a second half of the uploads
  took less than 5 ms at RustFS's pace, 17 ms at 2000 and 23 ms at 4000 a second, and nineteen of twenty less than 106, 120 and 121 ms.
  Half of the downloads took less than 2 ms at each pace, and nineteen of twenty less than 53 ms and 90 ms. The first count of 200,000
  objects took 18 minutes there at 2000 and at 4000: the disk sets the pace then.
- A bucket made while a count is under way waits for the rest of that count and for the next one. RustFS also throws away a count
  in which a bucket was made, in some cases, and counts again. Many new buckets one after the other can therefore wait longer.
- After its first full count a store that has no new buckets counts again in seconds.
- The services sync reads the sizes every 15 minutes, which comes on top.
- **The restart for it**: the upgrade of the platform to that release restarts the customers' store once ([what stops](managed-services.md#what-stops-and-for-how-long)).
  An update of the portal alone does not change the pace. Nor does an apply on an older platform release.
- **A store that falls behind is not silent**: the log of the API and the provider's page say when a bucket older than an hour has no size
  ([details](cloud-integration.md#when-a-rustfs-store-gives-no-sizes)).
- This was not measured on a real rotating disk or on a store of four hosts.

### Clients

An overloaded store can return HTTP `503` with the S3 error code `SlowDown`. S3 clients retry this response with backoff when they can replay the request. If retries run out, lower client concurrency. The gateway's per-address rate limit is separate and returns `429 SlowDown`.

From gateway chart 0.3.2 the current AWS CLIs and SDKs upload with their default settings. They send a PUT chunked, with
a checksum after the data and no `Content-Length`. **Up to chart 0.3.1 (ProxCloud `v0.16.0` and `v0.16.1`) the gateway
refuses these uploads with an HTML 400**, which the AWS CLI prints as `An error occurred () when calling the PutObject
operation`. Until the platform has the new chart, customers switch the extra checksum off, which brings the
length back:

- AWS CLI and SDKs: the environment variable `AWS_REQUEST_CHECKSUM_CALCULATION=when_required`, or
  `request_checksum_calculation = when_required` in the profile of `~/.aws/config`;
- boto3 also: `Config(request_checksum_calculation="when_required")`.

The setting does no harm on the new chart, so nobody has to remove it. The chart reaches a site with the platform's BOM:
upgrading the portal alone changes nothing ([Upgrade](#upgrade)).

Tried by hand on 2026-12-22 against chart 0.3.2 and RustFS 1.0.7, with files of 0 bytes, 6 bytes, 20 MiB and 150 MiB:

| Client | Result |
|---|---|
| AWS CLI 2.36.26 and 2.44.6 | Works with default settings: `s3 cp` of files and of a pipe, `s3 sync`, `s3api put-object`, `upload-part`. On chart 0.3.1 `s3api put-object` fails in both, `upload-part` and `s3 cp -` in 2.44.6 (not tried in 2.36.26), and `s3 cp` of a file in 2.36.26 |
| boto3 1.45.6 | Works with default settings; CI runs it |
| rclone 1.76.1 | Works with `provider = Other` and `upload_cutoff = 50M`. Without the second, a file between 64 and 200 MiB goes in one request and gets 413; `provider = AWS` uses virtual-host names, which do not resolve |
| s3cmd 2.4.0 | Works with `host_bucket` set to the plain host name |
| MinIO client (`mc`, built from source) | `cp` and `put` work; `mc pipe` needs `--part-size 16MiB`, its default part is larger than a request may be |

The store checks each upload: RustFS 1.0.7 compares the checksum a client sends with the data and answers 400
`BadDigest` when they differ, and `IncompleteBody` when the size is not the declared one. Neither stores an object.

**`aws:SourceIp`.** RustFS reads the client address from the rightmost `X-Forwarded-For` entry, which the gateway
sets to the TCP peer it saw: the tenant's address when nothing translates it, the Proxmox node's or the site
router's NAT address when something does (as with database `allowedCidrs`, [managed-dbaas.md](managed-dbaas.md)).
A bucket policy with an `aws:SourceIp` condition therefore sees that address, not the tenant's VM. Do not rely on
it as identity; the project keys and bucket policies are the boundary.

## The admin path

The same gateway carries the RustFS admin API (`/rustfs/admin/v3`, an S3 route, also on the S3 listener's port
9000 in-cluster) on two TLS ports: **9443** to the tenant store and **9444** to the internal store, both requiring
the same certificate and SNI as `s3.<site>`. They are restricted to `adminSources` (default the seed's API
sources) at two layers: the admin Service's `loadBalancerSourceRanges` (MetalLB shares `gatewayIP` with the tenant
frontend) and HAProxy's source ACL. Tenants never reach them; the tenant frontend (443) refuses the admin paths.
The portal uses 9443 for the `rustfs` provider row's admin calls and 9444 for the internal store's bootstrap, with
the root keys it generated and sealed.

The two store namespaces each carry an ingress fence (Cilium), admitting port 9000 only from the admin sources,
the host (readiness probes) and the gateway namespace; the internal store additionally admits namespaces labelled
`proxcloud.io/platform-role: dbaas`. This fence is load-bearing: RustFS trusts any internal peer's forwarded
address, so a store reached directly in-cluster would accept a caller's own client IP.

## Network and DNS

The gateway is one IPv4 address (`gatewayIP`) from the platform network's load balancer range, answering on
three TLS ports for the exact name `s3.<site>`: 443 to the tenant store, 9443 to the tenant store's admin API
and 9444 to the internal store's admin API. All three require the same certificate and SNI `s3.<site>`; the
Host header is `s3.<site>` (or `s3.<site>:443`) on 443 and `s3.<site>:9443` or `s3.<site>:9444` on the admin
ports. A request by the bare address, or with another name, fails.

**The DNS record.** One `A` record `s3.<site>` pointing at `gatewayIP`; no wildcard is needed (`*.s3.<site>` is
not offered, path-style only). Two kinds of clients must get an answer:

- customers' clients, from tenant networks; and
- the resolver of the host or pod that runs the ProxCloud API: the portal calls the gateway by this name on
  all three ports and verifies the certificate for it.

**From the portal to the gateway.** Allow outbound TCP from the API host to `gatewayIP`:

| Port | Path | What the portal uses it for |
|---|---|---|
| 443 | Tenant S3, `https://s3.<site>` | The S3 leg of the `rustfs` provider row's live connection check when the row is created (a `ListBuckets` with the store's root key), and the console's object reads and writes with a project's keys. |
| 9443 | Tenant store admin, `https://s3.<site>:9443` (`/rustfs/admin/v3`) | The row check's admin leg; root-keyed bucket create, delete and versioning, quotas, IAM users, keys and bucket policies, and the usage read the bucket sync uses (the provider row's `adminApiUrl`). |
| 9444 | Internal store admin, `https://s3.<site>:9444` (`/rustfs/admin/v3`) | The register stage's bootstrap check (`client.CheckRustFS`, recorded as `status.storeBootstrapDone`), each project's backup bucket and limited user when a project's first database needs a backup, and every 15 minutes the lifecycle rules of those buckets. |

The source address the gateway sees must be in `spec.objectStore.adminSources` (one to 16 IPv4 CIDRs with
prefixes from `/8` through `/32`). An empty list uses `spec.seed.apiSources`, which must then meet the same
limits and include the address the portal reaches the seed from. If something translates the portal's address
on the way to the platform network, list the translated address. On Compose the container usually leaves with
the host's address. The admin Service's
`loadBalancerSourceRanges` drops other sources, and HAProxy's `src` ACL closes their connections (up to gateway chart
0.5.4 it answers them `403`). `adminSources` may
overlap no tenant pool, sandbox network or public network; the Check row `object-store-admin-sources` fails when
one does. The route is the same one the API host already needs to the platform network (the seed and the
cluster's API on 6443); only the name and the ports 443, 9443 and 9444 are new.

**From customers' clients.** A customer's S3 client needs the DNS record for `s3.<site>` and TCP 443 only, from
a tenant network (which may reach the load balancer range). It never needs 9443 or 9444: tenants are not in the
admin sources, and the 443 frontend refuses the admin paths and the reserved first path components. In
`internal` mode the client trusts the downloaded CA; in the other modes the certificate must cover `s3.<site>`
([the gateway certificate](#the-gateway-certificate)).

**What the Check rows show.** `object-store-admin` and `object-store-tls` are warnings, never failures: a
missing path does not fail a check, and none of the object-store rows opens a connection to the gateway.

- `object-store-admin` is `warn` with "The admin frontend has not answered yet: the portal has not reached it
  with the root credential at s3.<site>." until a run recorded `status.storeBootstrapDone` from a successful
  9444 check; it also warns when the internal store's root-credential Secret is missing. It reads the cluster
  and the recorded status only, so a warning that stays after an install points at the DNS record, the route or
  `adminSources`.
- `object-store-tls` is warn-only, like `certificates`, and reads the gateway's certificate state in the
  platform cluster: in `internal` mode the `Certificate s3-gateway` and CA Secret `s3-ca` in the gateway
  namespace, with the CA sha256 sum and a warning within 30 days of the serving certificate's expiry; in
  `upload` mode the stored uploaded certificate (none stored, expiring or expired); in `issuer` mode the reference,
  readiness and expiry of `Certificate s3-gateway`; in `acme-dns-cloudflare`
  mode it states the mode, while `object-store-tls-acme` reads the ACME `Certificate s3-gateway` and prints a
  solver failure's reason verbatim (pointing at `kubectl describe challenge -n <gateway namespace>` when
  empty). That solver failure is about the DNS-01 challenge and the Cloudflare token, not the `s3.<site>` `A`
  record. A blocked admin path leaves the row as it was, possibly `ok`.
- `object-store-admin-sources` is `fail` when an `adminSources` CIDR overlaps a tenant pool, a sandbox network
  or a public network.

**The error when the admin ports are blocked.** In stage 10 (`register`, 5-minute limit), the run first proves
the internal store's admin path on `https://s3.<site>:9444` with the root key (until
`status.storeBootstrapDone` is recorded), then creates or adopts the `rustfs` provider; creating the row runs
its live check against `https://s3.<site>` (443) and `https://s3.<site>:9443`. A call that fails
does not end the run at once: the stage stays waiting with code `component_unhealthy` and one of these messages,
which carries the client error:

- "The internal store's admin frontend is not reachable with the root credential: …" for the 9444 check, which
  signs an S3 `ListBuckets` with the root key on `https://s3.<site>:9444` and then reads the admin API there.
  The client error is, for example, `Admin API https://s3.<site>:9444/rustfs/admin/v3: object store admin GET
  /list-canned-policies: 403 …` (a source HAProxy refused, up to gateway chart 0.5.4; from 0.5.5 it closes the connection, so the
  error is `EOF` or `connection reset by peer`), an `S3 endpoint
  https://s3.<site>:9444: …` or `x509: …` TLS error (the certificate or SNI of `s3.<site>`), or a dial error:
  `no such host` for a missing DNS record, `connection refused` or a timeout when a firewall or the admin
  Service's `loadBalancerSourceRanges` drops the port.
- "The object store provider could not be checked yet: object store connection check failed: Object store check
  failed: …" for the provider row's check. Its error names `S3 endpoint https://s3.<site>` (443) or `Admin API
  https://s3.<site>:9443/rustfs/admin/v3` (the admin leg).

If the stage's time limit passes, the run fails with code `component_unhealthy` and "The stage did not finish
before its deadline. …" plus the last message above (`register_timeout` only when the stage had no code yet).
Fix the DNS record, the route, the firewall or `adminSources`, then **Retry**: the checks are idempotent and the
bootstrap check is skipped once `status.storeBootstrapDone` is recorded. After an install, **Test connection** on
the provider's Connection tab runs the same check on the stored row and answers `400 Object store check failed:
…`; creating a row, or changing its connection (endpoints, region or keys), runs it too.

## The internal store and platform backups

A second RustFS instance, `objectstore-internal`, holds the platform's own data; it has no gateway address, DNS
name or certificate of its own and is reachable only in-cluster, through the admin port for the portal and the
fence for the database namespaces. The run creates no bucket on it and mints no shared user: each project gets its
own versioned backup bucket `cnpg-backups-<projectId>` and one limited user `cnpg-backup-<projectId>`, created by
the portal when the project's first database needs a backup, whose policy allows that bucket only (no shared
prefix) and denies bucket create/delete and bucket-configuration writes. The portal's lifecycle rules on these buckets
let deleted files go after one to two days, and the files of a deleted database after its retention
([when backup files leave the store](managed-dbaas.md#when-backup-files-leave-the-store)). Backups land under
`<databaseId>/` in the project's bucket, and the portal writes that pair (never the root key) into the database's
backup Secret in the project's namespace. The database provider row holds the internal store's admin key, sealed,
to create those buckets and users ([managed-dbaas.md](managed-dbaas.md#backups-and-restore)); a shared `cnpg-backups`
bucket created by an earlier platform candidate is left unused. Enabling object storage on a running platform
wires no existing database: new databases of an engine with backups have them from their creation, and the owner of an older one
turns them on, which can restart it
([managed-dbaas.md](managed-dbaas.md#backups-and-restore)). An installer-registered provider (an operator store)
is unchanged and keeps its own `cnpg-backups` bucket and `backups` prefix, with a key for each project from v0.19.1.

## Standalone capacity on the system group

Both RustFS stores are single-pod standalone instances on the platform's `system` node group: one Deployment each
on one proxmox-csi data claim, request 250m CPU and 512 MiB memory, memory limit 2 GiB, no toleration (the group
is untainted and the pods carry its node selector). On top of them the group runs ArgoCD, cert-manager, the
database and cluster controllers, MetalLB and the sandbox proxy when shared sandboxes are on.

- The Check row `capacity` counts each selected optional stateful component as 512 MiB on every `system` node.
- The Check row `object-store-space` requires the pair's whole data claims (`tenantSizeGiB` + `internalCapacityGiB`)
  to fit each system node's boot store with 15 % kept free, with the `std` StorageClass matching the boot storage.
  It is omitted once the run has recorded store inventory.
- Research measured the `homelab` system machine (2 cores, 4 GiB, one machine) with almost 2 GiB of working set
  before any store, and did not find room for two RustFS pods with headroom. A homelab site that enables the store
  should grow its `system` machine first. A machine size change is its own apply **before** an upgrade: edited
  together with an upgrade it fails `unexpected_rollout` ([managed-services.md](managed-services.md#upgrade-between-boms)).

## No independent copy

**There is no replica of either store off this platform's storage.** In standalone mode both stores are kept on the platform's own
Proxmox storage through proxmox-csi: if that storage is lost, so are they. The Check row `object-store-copy` is
always a warning that says so. Keep a copy elsewhere (a backup to another S3 endpoint or a mirror job) if the
data matters; off-host copy is a later decision. Database backups land on the internal store, which is on the same
host storage.

## Limits

- **Standalone: single node, no replication.** Each store is one RustFS process on one claim; there is no distributed erasure
  set, no second replica, and no failover inside the store. A RustFS pod restart keeps the objects (the claim
  survives); a node or storage loss loses them.
- **Path-style only**, one hostname `s3.<site>`; no virtual-host buckets, no website hosting.
- **No console, no FTP/FTPS/SFTP/WebDAV.** The console is off; the 1.0.7 build compiles FTPS and WebDAV in, and
  the run switches them off by environment, with the ingress fence denying every port but 9000.
- **Gateway limits.** One request body of at most 64 MiB (each multipart part included), 100 requests per second
  per source IPv4 per gateway replica, from chart 0.5.5 also 256 open connections (of 1,024 per replica), 60 s client and server timeouts, HTTP/1.1 only, no `Upgrade`; the admin paths
  and ambiguous paths (dot segments, encoded slashes, backslashes) are refused. Keys with repeated or leading
  slashes are normalised by the store. A chunked upload is taken only with a declared size, which the store
  enforces ([the chart's README](../deploy/charts/proxcloud-services-gateway/README.md#chunked-uploads)). From chart
  0.3.2 a refusal is an S3 error with a message; before, it was an HTML page.
  From chart 0.4.2, if the store sends no bytes for 12 s on a single-object GET or HEAD, the gateway tries once more
  with the usual 60 s timeout, without shortening the time allowed for pauses in a download. The AWS SDKs get this second try from chart 0.5.1.
- **Quota is fail-open** for a short window after a bucket is created and is not a billing guarantee.
- **Settings cannot change on a built pair** except the certificate source, `pagesWithoutCookies` and `meterEventHeader`; the two claims cannot be enlarged.
  Invalid claim settings an earlier release stored stop new applies at validation ([Upgrade](#upgrade)).
- **Single site.** The provider is the installation's own gateway; no cross-site replication.

## Upgrade

Sites moving from a release whose BOM has no object storage (any release before the one that pins the RustFS
components and services gateway) need no action on the upgrade itself: object storage is off by default, the
shipped BOM renders nothing for it, and an installation without a stored `spec.objectStore` block continues with
none.

- **Enabling on an upgraded site**: upgrade to the BOM that declares the store components, make sure the `system`
  group has room (grow the machines as its own apply **first**; see Capacity), then switch the block on and apply.
  An enabled block on a BOM without the components is refused, and so is any diff of a built block but `tls`, `pagesWithoutCookies` and `meterEventHeader`.
  `v0.16.0` itself refuses this apply on every platform that already runs (`object_store_preserved`, in stage
  `workload-platform`); a later release does not. Upgrade the portal, then apply again. The plan shows the first
  enable as the change `object-store`. The apply stops, with nothing created, at a volume that is bound to or was
  released by a store namespace, or that has no owner and the class `std`; other volumes, NFS and hostPath ones
  included, do not matter. The Check row `object-store-claims` says so before the apply, by the same rule: it fails and
  names the claims and volumes in the way, it also fails while the volumes of an installed platform cannot be read, and
  it is gone once both claims are confirmed. Delete a volume it names only when nothing needs its data, or take the setting
  back.
- **Enabled too early**: upgrading the portal does not move the platform, and the API saves an enabled pair also while
  the platform is still on a BOM without the stores (`status.bom` before `0.16.0`). The console no longer offers the
  switch there; the form of `v0.16.0` did. On such a platform the Check row `object-store` fails ("The BOM declares no
  object store route"), and with it every apply, Retry and upgrade, because the check reads the installed BOM. A run
  started through the API then marks the platform failed; what runs on it keeps running. The console switches these
  buttons off and says why. No store was built, so no data is at stake and the setting can be taken back: switch the stores off in step 1 of the
  page and save, or save through the API without `spec.objectStore`. Then upgrade the platform, enable the stores again
  and apply. In `v0.16.0` this could not be undone.
- **Upgrades with standalone storage on**: the BOM moves the RustFS chart/image and the gateway chart like any other
  pinned chart; the store rolls in place, one deployment per store, its data claim kept (`helm.sh/resource-policy:
  keep`). From gateway chart 0.3.3 to 0.4.0 no gateway pod is replaced: the two render the same. The BOMs from `0.19.0-rc.1` to `0.19.0` pin
  0.5.1, which also retries AWS SDK reads. Even from 0.4.2, with the same image, the configuration change replaces
  the two gateway pods one after the other. The `0.19.1` BOM pins 0.5.2 with HAProxy 3.2.31, so from `0.19.0` the pods are
  replaced once more. The `0.20.0-rc.1` BOM pins 0.5.4, which logs customer requests, and replaces them from every earlier release. The BOM after it pins 0.5.5, which takes object names with a percent sign and limits the connections of one source address, and replaces them from the candidate too. New requests can fail for some seconds. A pod of chart 0.3.3 or later finishes the transfers
  it holds for up to 295 seconds, one of an older chart for 30; what runs longer is cut, and the client repeats it.
  To a release up to `0.20.0-rc.1` the stores keep running from 0.18.x and later. To the BOM after it the customers' store
  [restarts first](managed-services.md#what-stops-and-for-how-long), from every earlier release, for [the pace of its count](#how-long-a-count-takes). From 0.17.x both restart, for their temporary files too. An update of the portal alone replaces no pod.
  An upgrade never moves the certificates or re-creates the claims; a mode change is its own apply. A
  second-major RustFS on-disk change would need a step down path its release notes state; read them before moving
  the pin.
- **Invalid claim settings from an earlier release**: an enabled block whose `tenantSizeGiB` or
  `internalCapacityGiB` is outside 1 to 65536 GiB, or whose `storageProfile` is not `std`. The portal upgrade keeps
  it as stored. Otherwise valid API `PUT` requests can still save unrelated changes or edit only `tls`, `pagesWithoutCookies` and `meterEventHeader`; the console
  may block TLS edits on an invalid block. Apply preflight names each invalid field, and new applies stop at
  validation, including certificate changes and upgrades (including the seed part). A resumed run that already
  passed validation does not repeat that stage. A save corrects them as long as no run built the stores; on a built
  pair they cannot be corrected. Before upgrading the portal, read `spec.objectStore`
  (`GET /api/v1/admin/platform/installations/{id}`); if stores were built with such settings, contact the maintainers
  before you upgrade.
- **In the operator console** (**Managed services**), an installation with the pair enabled is installed, applied and
  upgraded like any other, once the platform is on a BOM with the stores. `v0.16.0` switched off its **Apply this
  release**, **Retry**, upgrade and **Remove managed services** whatever the server said; a later release follows the
  server's plan. The server still refuses an apply
  with `object_store_preserved` when stores are recorded that the settings no longer enable, or when the claim journal
  names no operation of this installation; the page then shows why.
- **An interrupted creation of the two claims** (a lost or refused answer of the platform cluster, a cancelled run, a restart of
  the API) does not lose the pair. The run tries again by itself; after a failed or cancelled run press **Retry**. It
  looks for the claims `objectstore-data` and `objectstore-internal-data`, keeps the ones this installation's
  operation made, and creates what is missing. It stops with `object_store_preserved` only at a claim or volume of
  another origin, which it names and never takes or deletes. Delete that one only when nothing needs its data, then
  press **Retry**. In earlier releases every later apply was refused in this state; after the portal's
  upgrade **Retry** finishes such an installation too.
- **Removing** deletes both stores with their data. The console asks for the typed approval `delete the data` next to
  the installation's name whenever a store is recorded or the last run failed with `object_store_preserved`, and
  sends it as `deleteData`; the API takes the same field. Make a copy of your own first. The run
  deletes the recorded volumes with the CSI token.
  Without it the server refuses the Remove. **`v0.16.0` does not refuse a Remove of a completed pair**: it deletes both
  stores' disks without asking. Upgrade the portal before you use Remove on such a site. A Remove that `v0.16.0`
  started and the new portal resumes stops with `object_store_preserved`; what it already deleted is gone.
  After a Remove and a new install, the store does not know the S3 users of projects from before: a bucket create
  answers `409` and asks you to rotate the project's S3 credentials, which makes the user again.
- **Switching off** without a Remove is an API step: a save with `deleteData: "delete the data"` turns the block to
  `{"enabled": false}`, and an apply with the same approval disables the object storage provider and deletes the store
  Applications and the recorded volumes. From then on the portal makes no bucket there (`409`); a program that has a
  project's S3 keys can write until the store itself is gone.
  Object storage cannot be enabled again on that platform.
- **From v0.18.1 the bills end with the data.** When the Remove succeeds or the apply deletes the volumes, every project stops
  paying for its buckets. The hour in which that happens is the last one billed, and a project that is attached to the
  provider can be deleted. A run that failed or was cancelled before that ends nothing, although the console no longer offers
  the store to the customers: start it again. A store that does not answer is billed on, at the sizes read last
  ([What a Remove ends](managed-services.md#what-a-remove-ends)).
- **Earlier releases kept billing for deleted buckets and registry images** at the last size read. If you switched off the stores
  and the platform still runs, leave them off. Start another apply over the API with `{"kind":"apply","deleteData":"delete the data"}`.
  If you removed the platform, the old keys are gone. Confirm which disabled providers lost their data before installing
  again ([steps for a removed platform](managed-services.md#what-a-remove-ends)).
- **Sites that used the installer's object store** are a different path: the installer pins its own RustFS VM
  (`45-object-store.yml`, 1.0.4); the platform's store is a separate instance and does not adopt it.

## Advisories at the pin

When 1.0.7 was pinned, none of the project's 44 GitHub advisories affected it: each range ended at or before 1.0.1.
**That changed on 2026-12-21**: upstream published nine more, and all nine cover 1.0.7. The fixes are in RustFS 1.1.0;
this release still pins 1.0.7, and a later one moves it. Two of the nine bear on what this product uses:

- [GHSA-5w3q-7xwp-p66h](https://github.com/rustfs/rustfs/security/advisories/GHSA-5w3q-7xwp-p66h) (high, versions up to
  1.0.7): a bucket policy can grant what an identity policy explicitly denies. The product's project and backup users
  have such denies, for example on creating and deleting buckets, so do not rely on them against a bucket policy.
- [GHSA-f2x7-m8gh-p9q7](https://github.com/rustfs/rustfs/security/advisories/GHSA-f2x7-m8gh-p9q7) (moderate, 1.0.0 to
  1.0.7): the staged parts of a multipart upload can take more space than the bucket's quota allows. Watch the free
  space of the tenants' store.

Both ranges also cover the installer's own RustFS 1.0.4. The other seven are about the second object API next to S3, remote storage tiers,
legal holds, policy variables, table credentials, the recovery of an interrupted delete and the Console; the product
configures no storage tier and keeps the Console off, and the effect of the others here was not tested.

Two things outside the advisories bear on the design: the default build compiles FTPS/WebDAV code in,
switched off by environment and fenced on the network as above (they stay off unless enabled), and the binary
accepts legacy SigV2 and normalises repeated slashes — the gateway's ACLs refuse ambiguous paths and RustFS simple
mode reads only the gateway's single forwarded address. Most historical advisories were IAM policy-evaluation
bypasses, which is why the tenants' store and the platform's own store are separate instances.
