# Standalone Ironic site package (preview)

This package is off by default. It is not part of the ProxCloud Compose stack, application chart,
platform BOM, installer or Stage A workflow. Use only one package per private site: either the
standalone Compose profile on a dedicated management VM or the standalone Helm chart in a
dedicated platform namespace. It does not activate hardware, a tenant feature or a release gate.
Only offline rendering has been checked for this package; it is not qualified for production use.

The Helm chart is published as `oci://ghcr.io/mutex-solutions/charts/proxcloud-ironic`, version `0.1.1`, digest
`sha256:e27b43964dd38e61f361f59dddccf2261dd15cdb9d1f64ef691c1719e25a3e72`. You install it yourself: no platform run does.

For [new Proxmox servers](metal-hosts.md) you need chart `0.1.2`. Until it is published, install
`deploy/charts/proxcloud-ironic` from a checkout of this release: `0.1.1` accepts `networks.hosts` and ignores it.

## What runs

| Role | Runtime | Reach |
|---|---|---|
| Schema | `ironic-dbsync upgrade`, once before the APIs and conductor | MariaDB only |
| Conductor | `ironic`, a combined API and conductor; one instance per site | Install agent API `6385`, outbound Redfish HTTPS `443` and IPA `9999` |
| Portal API | `ironic-api`, no conductor or media mounts | Portal proxy only, HTTPS `6386`; lookups, heartbeats and inspection callbacks disabled |
| Media | Apache from the same image | Install HTTPS `8443` (`/agent_images/`), BMC HTTPS `8444` (`/redfish/`); no directory indexes |
| Database | Dedicated MariaDB, no SQLite fallback | TCP `3306`, private to the package |

Conductor RPC is authenticated TLS JSON-RPC on `6189`, confined to loopback within the
Helm engine Pod or the private Compose RPC network. It is not published. The agent API has no
administrative user file entries; only Ironic's upstream public/version and agent routes work
there. Media is not user-authenticated: generated boot ISOs may contain agent tokens, so
network isolation is mandatory even with TLS. The portal-side API is not a tenant API.

The portal connects to the portal API over HTTPS when its
[Metal site file](metal-a.md#site-file-wire-and-engine) names it in `engine`: the origin (`PORTAL_URL` of
this package), the CA of its certificate, and a login that has an entry in `portal/htpasswd`. The
portal verifies the certificate and its host name. An operator-provided Unix-socket gateway that
forwards only the supported read still works; it is not included. Do not point the portal at the
combined API or media listeners.

## Inputs and provenance

- The [Metal3 Quay tag metadata](https://quay.io/api/v1/repository/metal3-io/ironic/tag/?specificTag=release-40.0)
  identifies the pinned Linux amd64 image
  `quay.io/metal3-io/ironic@sha256:388c1420dcde9b7bbcb1a7ec8ce8803720becf125cc8db4b160ba9bfca67fbb6` (registry tag `release-40.0`).
  Its [immutable build source](https://github.com/metal3-io/ironic-image/tree/508c796bed1df2987de2398f7edaa4ecdb30ba75)
  selects [Ironic `3e58211d`](https://opendev.org/openstack/ironic/commit/3e58211d98f748a0ba5cd702931c0675a716e334):
  `40.0.1.dev1` on `bugfix/40.0`, not exactly tag `40.0.0`. No fork or image rebuild. One inspect interface is added from the package's own files, see below.
  `release-39.0` was left because its newest build keeps Python libraries with known high and critical findings that
  have a fix. Both have the same database schema: `ironic-dbsync` of 40.0 changes nothing in a database made by 39.0.
- The [official Docker Hub MariaDB 11.8 index](https://hub.docker.com/v2/repositories/library/mariadb/tags/11.8)
  returned `docker.io/library/mariadb@sha256:2b25eed044d8a905fc485627cd479a424b44561ae5f5a39b63cc3e89edbb20d8` (registry tag `11.8.10`).
  These are provenance checks of the registry references, not image signature verification,
  runtime qualification, publication or mirroring. The CI security scan (`security-scan.yml`, job
  `base-images`) scans both pinned digests with Trivy on every pull request that touches them and
  in the daily run, and reports a pin that stops naming a linux/amd64 image and the high and
  critical findings. **The OS (RPM) packages of the engine image are not scanned**: it is built on
  CentOS Stream 9, which Trivy names but does not read, so its result covers only the Python
  packages. The MariaDB image is scanned with its OS packages. The scan never rebuilds, copies or
  republishes an image.
- Stage operator-verified and mirrored [upstream IPA files](https://tarballs.opendev.org/openstack/ironic-python-agent/dib/files/)
  as `ipa/ironic-python-agent.kernel` and `ipa/ironic-python-agent.initramfs` on the read-only source
  artifact volume. The package has no default IPA URL or hash; the conductor refuses to start
  if either SHA-256 differs from the operator-supplied value. Stage only approved/checksummed
  OS images under `os-images/` on that volume. This package does not implement an OS artifact
  pipeline. Customer ISOs do not belong here: the [portal serves them](metal-iso.md).
- Provide a separate **encrypted** MariaDB filesystem and separate private working-media
  filesystem. Encrypt the media and its backups too. Back up the DB independently of the portal
  PostgreSQL; it can contain BMC logins. Do not share any database, credentials, artifact mounts
  or working directory across locations.

### Private input files

Compose uses paths under `IRONIC_SITE_DIR` on the dedicated management VM; Helm uses existing
Secrets and PVCs in the release namespace. Do not put values in the repository, `.env`, Helm
values or process arguments. Use read-only mounts and restrict host files to the intended
service (the Ironic roles run as UID 997/GID 994). The startup helper passes only paths to the
upstream binaries; oslo config with the database/RPC login is written in process-private tmpfs.
MariaDB uses its official `_FILE` entrypoint contract, which reads the values internally during
startup. A Secret reference is not encryption: enable Secret encryption at rest and restrict RBAC.

| Compose subdirectory / Helm key | Required files or Secret data keys |
|---|---|
| `db` / `database` | `password`, `root-password`; only MariaDB mounts the root password |
| `rpc` / `rpc` | `username`, `password` (ASCII letters, digits, `_` and `-`); `htpasswd` (matching bcrypt entry) |
| `portal` / `portal` | `htpasswd` (bcrypt); `tls.crt`, `tls.key` |
| `agent-tls` / `agentTLS` | `tls.crt`, `tls.key`, `ca.crt` |
| `media-tls` / `mediaTLS` | `tls.crt`, `tls.key` |
| `bmc-ca` / `bmcCA` | `ca.crt` (Redfish CA bundle) |

Use CA-signed endpoint certificates with matching names. The conductor's certificate must
also match `ironic-conductor` on Compose or IP SAN `127.0.0.1` on Helm for TLS RPC, and its CA
bundle must cover the agent API and install media. Only the conductor writes the working-media
volume: the install listener follows Ironic's cache links under `/agent_images/`. The BMC must
trust the media CA. Use HTTPS
for Redfish, preserve certificate verification on each node and select qualified HTTPS virtual
media support explicitly; this package does not verify a BMC's settings. All public-facing
addresses in this document refer to private site networks, not the Internet.

## Rendering and site network boundary

From the repository root, these commands render only; they do not start containers, pull images,
apply manifests or handle credentials:

```sh
docker compose -f deploy/compose/compose.ironic.yaml config
docker compose --profile ironic -f deploy/compose/compose.ironic.yaml config
helm template ironic deploy/charts/proxcloud-ironic
helm template ironic deploy/charts/proxcloud-ironic -f deploy/tests/fixtures/ironic-fake-values.yaml
```

**Compose.** Use `compose.ironic.yaml` alone, never as an overlay on a portal Compose file.
All five roles require the `ironic` profile. The package publishes no host ports. Provide
three distinct, non-bridged Docker networks bound/routed to the corresponding site sides:
`IRONIC_COMPOSE_PORTAL_NETWORK`, `IRONIC_COMPOSE_INSTALL_NETWORK` and `IRONIC_COMPOSE_BMC_NETWORK`.
Give each its own IPAM subnet. Set `IRONIC_COMPOSE_PORTAL_IP`, `IRONIC_COMPOSE_AGENT_IP`,
`IRONIC_COMPOSE_INSTALL_MEDIA_IP` and `IRONIC_COMPOSE_BMC_MEDIA_IP` to addresses on those networks
outside their dynamic address pools. If the default RPC subnet overlaps another network, set
`IRONIC_COMPOSE_RPC_SUBNET`, `IRONIC_COMPOSE_RPC_IP` (the conductor's fixed address) and
`IRONIC_COMPOSE_RPC_IP_RANGE` (Docker's dynamic allocation CIDR) together. Both the fixed address
and the dynamic range must be inside the RPC subnet, and the range must exclude the fixed address.

Supply `IRONIC_PORTAL_URL`, `IRONIC_AGENT_URL`, `IRONIC_INSTALL_MEDIA_URL`, `IRONIC_BMC_MEDIA_URL`
as HTTPS origins with no path; supply `IRONIC_IPA_KERNEL_SHA256`, `IRONIC_IPA_RAMDISK_SHA256`.
The media working bind is `media/`, data bind `database/`, and immutable sources bind `artifacts/`
under the site directory. Set host/firewall route policies to allow exactly the paths above;
attachment to an external Docker network is not a source allowlist or a replacement for site ACLs.

**Helm.** Defaults render nothing. The explicit `enabled: true` path requires all inputs in
[`values.yaml`](../deploy/charts/proxcloud-ironic/values.yaml) and references existing PVCs; it does
not create public Services, node ports, host networking, ingress, CNI attachments or TLS Secrets.
The four private ClusterIP Services and allowlisted NetworkPolicies are not a way to reach site
hardware on their own. Use operator-supplied private routing/TCP passthrough or an equivalent
site attachment that preserves source identities and enforces policy; do not merge the site
networks. Verify the actual addresses seen by the enforcing CNI after DNAT/SNAT, site routing in
both directions, and split DNS resolution. For conductor image-cache verification, the install
media name must resolve to its ClusterIP from the Pod and to the private route from agents.
If node-local DNS, secondary interfaces or node-originated traffic escape standard NetworkPolicy,
enforce the same allowlist outside it or do not enable the site. NetworkPolicies are additive;
never grant a wider exception via another policy. Use a dedicated namespace inaccessible to
tenants. For [customers' own ISOs](metal-iso.md#allow-it-for-operators) the conductor also downloads from the
portal: `isoServer.cidr` and `isoServer.port` allow exactly that address, and are empty by default. Do not run both packages for one site.

For [new Proxmox servers](metal-a.md#site-file-wire-and-engine) (`hosts` of the portal's site file), from chart `0.1.2`:

- `networks.hosts` is where the agent of such a server is. It uses the address that the server gets in the
  management network, not one of the install network. The value opens the agent API (`6385`) and install media
  (`8443`) from there, and the agent (`9999`) and `8443` to there. The address of the one new server as a
  `/32` is enough. Empty by default. It may overlap the other networks, because the portal's hosts and the
  BMCs are often in the management network too.
- `isoServer` must lead to `hosts.baseURL`: the conductor downloads the installer there. There is one
  `isoServer`, so use the same origin as `rental.isoBaseURL` when the site has both.

With Compose, route and allow the same paths on the install network: that package has no list of source addresses.

The check of such a server uses the inspect interface `proxcloud-off-only` (`files/proxcloud_inspect.py`), which the
conductor loads at its start. The engine's own `agent` inspection switches a machine off before it starts it. This one
asks the BMC first and refuses a machine that is on, and until the agent has answered it sends no power request but the one to
switch on, also after an error or a timeout. Rental servers keep `agent`. With Compose, start the conductor again after
you have taken the new files. An older package cannot work with the record of such a server: cancel a server that is on
its way before you go back to one. Repeat `python3 deploy/tests/test_ironic_inspection.py` (needs Docker) before you change the
engine image.

## Qualification and lifecycle

The native configuration disables debug and fast-track, enables node history, limits hardware
to Redfish virtual media, reads firmware versions through Redfish (it never updates any), and uses no DHCP/PXE or external control-plane services. Full-device erase
is configured, metadata-only erase is disabled, and automatic cleaning is **off**: the portal
[starts the erase itself](metal-delivery.md#prepare-a-machine-for-stock) after it has compared the
machine and its disks. It needs `node_history` and `record_step_flows_in_history`. The agent also collects the PCI devices
(`ipa-inspection-collectors`), which the [BIOS profiles](metal-gpu-profiles.md) need. The engine's
record of the power follows the machine (`force_power_state_during_sync` is off, since chart `0.1.1`).
Chart `0.1.0` and the Compose files of that time switch a machine back to the recorded state within
two minutes, also one that an operator or its customer has switched off: move to the newer chart, or
take the newer files and start the conductor again. Do not treat Ironic `available` as
proof of sanitization or `active` as proof of delivery. The powered-off hand-over, the wire
transitions and the guarded return are the [portal's](metal-delivery.md#installation-and-delivery-of-a-rental);
they need `deploy_forces_oob_reboot`, which the portal sets on each node, and `fast_track` off. The
portal also asks for the first boot step (`boot_instance`) with priority 0. That a deploy then ends
powered off is measured for the pinned image and is not a documented promise: repeat that test before
you change the image. Backups, registry scan/signature gate, supported BMC matrix and a
console are not supplied by this package.

Before any live use, verify negative connectivity tests from tenant/peer networks, both TLS
API paths, BMC media and IPA action TLS, per-device cleaning evidence, powered-off hand-over
with interrupted deploys, and backups/restore in isolation. For an upgrade, freeze new work,
drain and reconcile all leases, take and verify a backup, stop the old engine, and have exactly
one schema runner upgrade the DB before starting the new engine. Do not use rolling or concurrent
conductors.

When upgrading a Compose site whose RPC network predates the dynamic address range, use the same
standalone project name and site settings. If you use a custom `IRONIC_COMPOSE_RPC_SUBNET`, first
set `IRONIC_COMPOSE_RPC_IP_RANGE` to a CIDR inside that subnet that excludes the conductor's fixed
address. After draining the site and verifying the backup, run from the repository root:

```sh
docker compose --profile ironic -f deploy/compose/compose.ironic.yaml down
```

Do not pass `--volumes`. Leave the site directory and external networks in place. This `down`
is required before the first `up` with the updated file: `up` alone can reconnect the existing
conductor without its fixed RPC address or DNS alias. After `down` succeeds, start with the updated
file:

```sh
docker compose --profile ironic -f deploy/compose/compose.ironic.yaml up -d
```

A Helm rollback or older digest does not undo a DB migration; rehearse
restore with the proper matching versions while hardware traffic is fenced, then reconcile live
state before releasing the fence. Turning the package off or removing its release must not
remove the externally managed data. If the database is lost, see
[the way back](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database).
