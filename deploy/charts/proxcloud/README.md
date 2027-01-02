# proxcloud

Helm chart for the ProxCloud platform: the `proxcloud-api` Go service, the
customer console (`ui`) and the operator console (`admin`), PostgreSQL-backed
durable jobs (no broker), and optionally Keycloak (codecentric/keycloakx, running the official
`quay.io/keycloak/keycloak` image).

Three ways to install it:

| You have | Use | Datastores |
|---|---|---|
| Any Kubernetes cluster, nothing else installed | [Quick start](#quick-start-one-command) (`values-quickstart.yaml`) | bitnami PostgreSQL, bundled Keycloak; no broker |
| A cluster running CloudNativePG | [Production install](#production-install) (`values.yaml` defaults) | operator-managed PostgreSQL `Cluster`; no RabbitMQ/operator |
| Proxmox VE hosts and no cluster yet | [`make install`](../../../docs/install.md), which builds the cluster and deploys this chart | operators |

Docker Compose (`docker compose up` at the repo root) is the fourth option, for a
single development machine.

**Release status (2026-12-29):** the chart/BOM selects `v0.19.1`, the current stable
release (after the first stable `v0.4.0`; it has breaking API changes, see the
changelog). Its tag publishes this chart version
and the images; verify the actual public chart and image artifacts before
installation. Public development container tags are not a versioned release. A
clean install from the published artifacts and live installer/split-mode
acceptance have not been performed for this release. Use the source-build path
below or explicitly pin a compatible verified set of images; do not treat a
successful render/CI run as production acceptance.

### Optional Vault continuity disk

Use `api.vaultContinuity.hostPath` and `api.vaultContinuity.domain` to attach an
independent local filesystem to a single API replica. Follow the
[continuity setup and upgrade precautions](../../../docs/vault-continuity.md#independent-online-anchor)
before enabling Vault.

### Optional private listener for enrolled Vault edges

`api.vaultNative.enabled` is off by default. On a site already running
managed services, an operator may enable it for a compatible API image by
setting `api.vaultNative.existingSecret` and `api.vaultNative.allowedSources`.
Use a **dedicated pre-existing Secret** in the portal namespace. The chart
projects exactly three keys, read-only, under `/etc/proxcloud/vault-native/`:

| File | Purpose |
|---|---|
| `tls.crt` | Portal server certificate and chain for the edge's pinned `portalHost` |
| `tls.key` | Matching portal server private key |
| `edge-client-ca.crt` | Dedicated CA authorized to sign the native edge client certificates |

The listener accepts only TLS 1.3 and a separately pinned client leaf with
digital-signature usage, clientAuth as its sole extended key usage, and the
single URI SAN `spiffe://proxcloud/vault-edge/<installationID>`. It does not
accept a public web certificate, the private OpenBao client or a bearer alone.
The API loads these files at startup: roll the Deployment when they rotate.
Never put PEM data in Helm values or use the API/CSI credentials for this port.

There is one dedicated Service, `<fullname>-vault-native:9446`. It is a
**ClusterIP** by default. For an edge outside the portal cluster, set
`api.vaultNative.loadBalancerIP` to a free, privately routed IPv4 address from
a load balancer that supports fixed IPs and preserves source IPs. Use the same
IP as `vault.native.portalAddress`. The chart then renders a **LoadBalancer**
with `externalTrafficPolicy: Local`, no listener NodePort, and source ranges
from `allowedSources`. The general Ingress, HTTPRoutes, API and management
Services do not route to it. List the actual edge egress IPv4 addresses that
reach the portal, each as a `/32`. Review other policies selecting the API
pods: Kubernetes NetworkPolicy grants are additive. Do not advertise this VIP
on a public network or publish it through public ingress. Enabling it neither
enrolls an edge nor makes Vault ready.

`api.vaultNative.oidcSecret` names the Secret with the `client-secret` of the
`proxcloud-vault` client, and `api.vaultNative.oidcCASecret` one with the `ca.crt`
of an issuer that no public CA signed. See
[Connect the portal](../../../docs/managed-vault-public-tls.md#connect-the-portal).

## Quick start (one command)

Brings up api, ui, admin, PostgreSQL durable jobs and Keycloak with its realms on a
fresh cluster (kind, k3d, minikube or a real one) with no operators. Needs
`helm` 3.8+, `kubectl` and a default StorageClass.

**Images first.** The chart pulls `ghcr.io/mutex-solutions/proxcloud-{api,web,admin}`
at the chart's `appVersion` (`v0.19.1`). **Verify the release's images are
published and pullable before using these pull defaults.** Otherwise use images
built from the checkout containing the PostgreSQL job engine, or explicitly pin a
known compatible new image/tag/digest. Do not point the new chart at a v0.3.x API:
it requires RabbitMQ and cannot use these defaults. Until the release images are
verified pullable, build the three images from the core-containing checkout and
load them into the cluster:

```sh
docker build -t proxcloud-api:local -f deploy/Dockerfile --build-arg REVISION="$(git rev-parse HEAD)" .
docker build -t proxcloud-web:local --build-arg APP=client web
docker build -t proxcloud-admin:local --build-arg APP=admin web
kind load docker-image proxcloud-api:local proxcloud-web:local proxcloud-admin:local
# k3d: k3d image import <same three>; minikube: minikube image load <each>;
# a real cluster: push them to a registry it can pull from and use that name below.
```

and add this flag to the `helm install` below:

```sh
--set api.image.repository=proxcloud-api,api.image.tag=local,ui.image.repository=proxcloud-web,ui.image.tag=local,admin.image.repository=proxcloud-admin,admin.image.tag=local
```

Without it, or a published release, the pods stay in `ImagePullBackOff`.
Then install:

```sh
helm repo add codecentric https://codecentric.github.io/helm-charts
helm repo add cnpg https://cloudnative-pg.github.io/charts
helm dependency build deploy/charts/proxcloud
helm install proxcloud deploy/charts/proxcloud -n proxcloud --create-namespace --wait --timeout 15m \
  -f deploy/charts/proxcloud/values-quickstart.yaml \
  --set api.encryptionKey=$(openssl rand -hex 32) \
  --set postgresql.auth.password=$(openssl rand -hex 16) \
  --set keycloakConfigCli.adminPassword=$(openssl rand -hex 12)
```

No secret has a default: the three `--set` flags generate them, and
`helm get values proxcloud -n proxcloud` reads them back. Treat that output and Helm
release metadata as sensitive; for a long-lived site use pre-created Secrets as
below. Install time depends on image downloads, storage and database/Keycloak
startup; the API can restart while dependencies become ready. Do not use a fixed
startup time as an acceptance check.

When it finishes, the release notes print the port-forwards. Run them and keep
them running:

```sh
kubectl -n proxcloud port-forward svc/proxcloud-api 8180:8080 &
kubectl -n proxcloud port-forward svc/proxcloud-ui 8182:80 &
kubectl -n proxcloud port-forward svc/proxcloud-admin 8183:80 &
kubectl -n proxcloud port-forward svc/proxcloud-keycloak-http 8190:80 &
```

| Open | Sign in with |
|---|---|
| Customer console http://localhost:8182 | Register an account on the sign-in page (realm `proxcloud`). |
| Operator console http://localhost:8183 | `admin` and the password from `kubectl -n proxcloud get secret proxcloud-keycloak-admin -o jsonpath='{.data.admin-password}' \| base64 -d` |
| Keycloak http://localhost:8190 | The same `admin`. |

These URLs are written into the tokens and the consoles, so keep the ports. The
seed Job has already written the platform and billing configuration, so a new
customer can create an organization and a project straight away. Next, register
a Proxmox VE cluster in the operator console (System → Cloud providers, see
[`docs/proxmox-permissions.md`](../../../docs/proxmox-permissions.md)) and run
`deploy/seed/seed-operator.py` for flavors, a price plan and the default quota
([`docs/development.md`](../../../docs/development.md#seed-an-operator-setup)),
pointed at the API's port-forward and signed with an Admin API key made in the
API pod (no client takes the password grant):

```sh
PROXCLOUD_API=http://localhost:8180/api/v1 \
PROXCLOUD_ADMIN_KEY="$(kubectl -n proxcloud exec deploy/proxcloud-api -c api -- proxcloud-api admin-key create -description seed)" \
deploy/seed/seed-operator.py --provider "<provider name>"
```

Check health on the management port:

```sh
kubectl -n proxcloud port-forward svc/proxcloud-api 8181:8081 &
curl localhost:8181/actuator/health/readiness   # readiness uses PostgreSQL; no RabbitMQ dependency
```

The quick start is not for production: one replica of everything, plain HTTP,
and Keycloak's own administrator doubles as the platform operator.

### Expose the quick start with an Ingress

To reach it from other machines instead of port-forwards, give each component a
host on your ingress controller and change every `localhost` URL to match,
for example with `example.org`:

```yaml
# my-values.yaml, used with -f values-quickstart.yaml -f my-values.yaml
api:
  selfUrls: {base: https://app.example.org, api: https://api.example.org, ui: https://app.example.org, admin: https://admin.example.org}
  ingress: {enabled: true, className: nginx, host: api.example.org}
ui:
  ingress: {enabled: true, className: nginx, host: app.example.org}
admin:
  ingress: {enabled: true, className: nginx, host: admin.example.org}
auth:
  main: {issuer: https://id.example.org/realms/proxcloud}
  admin: {issuer: https://id.example.org/realms/master}
  adminApi: {issuer: https://id.example.org/realms/master}
keycloakx:
  command: [/opt/keycloak/bin/kc.sh, start, --http-enabled=true, --http-port=8080,
            --proxy-headers=xforwarded, --hostname=https://id.example.org, --hostname-backchannel-dynamic=true]
  ingress:
    enabled: true
    ingressClassName: nginx
    rules: [{host: id.example.org, paths: [{path: /, pathType: Prefix}]}]
```

Add `tls` blocks for HTTPS. On plain HTTP to a host other than `localhost`, set
`keycloakConfigCli.sslRequired: none`, `keycloakConfigCli.requirePkce: false`,
`ui.allowInsecureAuth: true` and `admin.allowInsecureAuth: true`:
a browser has no WebCrypto outside a secure context, so PKCE cannot work there, and
without the last two the consoles refuse to sign in over plain HTTP
([configuration](../../../docs/configuration.md#consoles-browser-runtime)).

## Production install

This section describes production-oriented configuration, not a certification of
the release or a clean public-artifact install. Plan TLS, backups and
restore validation, OIDC access boundaries, resource capacity and observability
for your site; the HTTP/one-replica quickstart is not production configuration.
The defaults expect the [CloudNativePG](https://cloudnative-pg.io/) operator
to run in the cluster already. No RabbitMQ cluster/operator is required:

```sh
helm repo add codecentric https://codecentric.github.io/helm-charts   # once per machine
helm repo add cnpg https://cloudnative-pg.github.io/charts
helm dependency build deploy/charts/proxcloud
helm install proxcloud deploy/charts/proxcloud -n proxcloud --create-namespace -f my-values.yaml \
  --set api.encryptionKey=$(openssl rand -hex 32) \
  --set postgresql.auth.password=$(openssl rand -hex 16)
```

`my-values.yaml` sets at least `api.selfUrls.*`, `auth.*.issuer` and the ingress
or Gateway API blocks. For a long-lived install put the secrets in your own
Secrets (`api.existingSecret`, `cnpg.existingSecret`,
`keycloakConfigCli.existingSecret`) instead of `--set`. `installer/` shows a
complete production set: `installer/playbooks/templates/app-proxcloud.yml.j2`.

## Values you set

| Value | Default | Meaning |
|---|---|---|
| `api.encryptionKey` | — (required) | Data-at-rest key (`PROXCLOUD_ENCRYPTION_DEFAULT_KEY`). Never change it after install: stored secrets become unreadable. |
| `api.existingSecret` | `""` | Your Secret with writable-primary `db-url`, `encryption-key` and `sso-client-secret` when SSO is enabled; optional `db-read-url` is history/metrics only. No broker key required. Old Secrets missing the read key still work. |
| `api.selfUrls.{base,api,ui,admin}` | `""` | Public URLs (`PROXCLOUD_SELF_*`): mail links, redirects, MCP metadata; ui and admin also form the CORS list. |
| `api.corsAllowedOrigins` | `[]` | Extra CORS origins. |
| `api.metrics.enabled`, `api.metrics.port` | `false`, `9464` | [Private operator metrics](../../../docs/monitoring.md#switch-it-on) on a headless Service, one target per API pod. Never exposed on the public Service or ingress. |
| `api.metrics.existingSecret`, `api.metrics.tlsSecret` | `""` | Required bearer Secret (key `token`, at least 32 characters without whitespace) and optional `kubernetes.io/tls` Secret. Without TLS the bearer travels in clear text. |
| `api.metrics.from` | `[]` | NetworkPolicy peers of the scraper. Empty admits none. Check your network plugin and other policies: ingress grants add up. |
| `api.metrics.serviceMonitor.{enabled,labels}` | `false`, `{}` | For Prometheus Operator: install the CRD first. Match your monitor selector with `labels`. The monitor uses the token Secret, a 20,000 sample limit and, with TLS, the server name `<metrics-service>.<namespace>.svc`. It sets the labels `job="proxcloud-api"` and `site` (`<namespace>/<release>`), which the alerts and the dashboard use. |
| `api.metrics.prometheusRule.{enabled,labels}` | `false`, `{}` | For Prometheus Operator: load the [portal's alerts](../../../docs/monitoring.md#alerts). Install the CRD first and match your rule selector with `labels`. Needs `api.metrics.enabled`. |
| `api.tracing.{endpoint,headersSecret,caSecret}` | `""` | OTLP HTTP/protobuf collector base URL (empty disables export). Optional Secrets supply `headers` and `ca.crt`. Keep credentials out of the URL and values. |
| `api.tracing.{sampler,samplerArg}` | `""` | [Sampling](../../../docs/monitoring.md#traces), for example `parentbased_traceidratio` and `"0.1"`. |
| `api.projectMetrics.enabled` | `false` | Let customers [scrape project resources](../../../docs/api.md#project-metrics) through the normal API, independently of operator metrics and traces. |
| `api.defaultRegion` | `""` (`default`) | Region assumed when a provider names none. |
| `api.updateCheck` | `"on"` | The daily [update check](../../../docs/update-check.md): `on`, `off`, or `log` (the request goes to the API's log, nothing is sent). The first request leaves at the first start: set `off` at the install for none at all. `DO_NOT_TRACK=1` and `HTTPS_PROXY` go through `api.extraEnv`. |
| `api.jobs.schedulerEnabled` | `false` | Admit new scheduled billing/sync work. Opt in deliberately after fresh-install verification or the migration/cutover checklist; false does not stop existing durable workers. Any value but `true` or `false` is refused. |
| `api.certificates.letsencrypt` | `false` | `true`: customers get certificates from Let's Encrypt through the portal, which renews them ([how](../../../docs/configuration.md#certificates-the-portal-gets)). It accepts the subscriber agreement of Let's Encrypt. A test authority goes through `api.extraEnv` |
| `api.jobs.maintenanceEnabled` | `true` | The portal's own upkeep ([maintenance jobs](../../../docs/jobs-scheduling.md#maintenance-jobs)). It charges nothing and runs with `schedulerEnabled: false` too. `false` only to start a restored database without new timed jobs; work already queued in it still runs. |
| `api.jobs.debugTriggers` | `false` | `true` or `false`; any other value is refused. On-demand `POST :8081/debug/*` triggers, with no authentication: any pod that can reach the API pod can run them. Development and lab only. `schedulerEnabled` does not expose them; in production run a job on demand with the authenticated `/api/v1/admin/job/*` endpoints ([jobs-scheduling.md](../../../docs/jobs-scheduling.md#manual-triggers)). |
| `api.jobs.workerConcurrency` | `2` | Bounded workers per API pod, `1..16`; always run even with scheduler/debug off. |
| `api.jobs.pollInterval`, `api.jobs.leaseDuration` | `1s`, `1m` | Go durations, `100ms..1m` / `10s..10m`. |
| `api.shutdown.delaySeconds`, `api.shutdown.graceSeconds` | `5`, `960` | A stopping API pod answers not ready for `delaySeconds`, then lets running requests finish for up to `graceSeconds`. `terminationGracePeriodSeconds` is their sum plus 30. Server creates, rebuilds, server images and load balancer creates are durable jobs that another pod can resume. Importing an image from a URL still runs inside its request (up to an hour) and is cut when the grace ends. A stopping console pod serves for 5 more seconds; that is fixed. |
| `api.jobs.rabbitFanout` | `false` | Deprecated; **true is a migration error**, not a legacy consumer opt-in. |
| `jobsMigration.*` | unset | Existing upgrades require retain/cutover + stopped old producers/consumers, drain/reconciliation and snapshot evidence ([runbook](../../../docs/postgres-jobs-migration.md)). |
| `api.billing.{provider,url,token,timeout,callbackToken}` | `native` | `external` hands rating to a separate billing service ([`docs/configuration.md`](../../../docs/configuration.md)). |
| `api.mail.{from,businessName}`, `api.mail.smtp.{host,port,username,existingSecret,passwordKey}` | off | Bootstrap SMTP gateway; operators can also set mail in the console. `smtp.host` and `from` are both required: with the host alone the chart does not render. `PROXCLOUD_MAIL_SMTP_HOST` and `PROXCLOUD_MAIL_FROM` in `api.extraEnv`, also empty ones, win over them and are checked the same way. |
| `api.csiGateway.{enabled,url,allowedCIDRs,service.*}` | off | Listener for tenant clusters' proxmox-csi controllers ([`docs/managed-k8s.md`](../../../docs/managed-k8s.md)); needs cert-manager. Off: no Kubernetes cluster gets block volumes. To turn it on, set `enabled`, `service.loadBalancerIP` (a free address of your load balancer that the platform's nodes reach) and `allowedCIDRs`; an empty `url` is made from that address and `port`. `allowedCIDRs` are the platform's nodes (the Check's row `block-volumes` names them); empty refuses everyone. The Proxmox token it uses is made by the portal: by the install of managed services, or with **Turn on block volumes** on the Proxmox provider's page. |
| `api.csiGateway.extraHosts` | `[]` | Additional DNS names and IP addresses on the gateway's server certificate. The URL and CA stay the same. |
| `api.replicas` | `1` | Keep one API replica in production. See [what replicas share](#multiple-replicas-preview). |
| `strategy`, `progressDeadlineSeconds`, `podDisruptionBudget` under `api`, `ui` or `admin` | unset | Deployment rollout settings and an optional disruption budget (`minAvailable` or `maxUnavailable`) for that component. |
| `api.image.{repository,tag}`, `ui.image.*`, `admin.image.*` | `ghcr.io/mutex-solutions/proxcloud-{api,web,admin}`, appVersion | Images. |
| `api.ingress`, `ui.ingress`, `admin.ingress` | off | Per-component Ingress (`enabled`, `className`, `host`, `path`, `annotations`, `tls`). |
| `gateway.{enabled,parentRefs,hostnames.*}` | off | Gateway API HTTPRoutes instead of Ingress. |
| `auth.main.issuer` / `auth.admin.issuer` / `auth.adminApi.issuer` | `""` | Public issuer URLs of the customer, operator and machine realms; empty turns a realm off. |
| `auth.*.discoveryUri` | `""` | Where the api fetches the OIDC metadata when the public URL is not reachable from the pod. |
| `auth.sso.{enabled,clientSecret,reservedDomains}` | off | Per-organization single sign-on. |
| `cnpg.{enabled,installOperator,instances,storage.*,existingSecret}` | on, operator present | CloudNativePG `Cluster`; API/queue/finance always connect to `-rw`. |
| `cnpg.statusReadReplica` | `false` | Opt-in status/history/metrics reader at `-ro`, requires `instances >= 2`; never worker/finance input. |
| `cnpg.synchronous`, `cnpg.parameters` | unset | Passed to the Cluster's `spec.postgresql`. Quote parameter values. |
| `cnpg.affinity`, `cnpg.primaryUpdateMethod`, `cnpg.env` | unset | Passed to the Cluster's `spec`. The environment applies to instances, not the operator. |
| `postgresql.enabled` | `false` | bitnami PostgreSQL subchart instead. |
| `postgresql.auth.{username,password,database}` | `proxcloud`, — (required), `proxcloud` | Database owner, for CloudNativePG and bitnami alike. |
| `externalPostgresql.*` | — | Your own PostgreSQL (`host`, … or `existingSecret` with the full DSN). |
| `externalPostgresql.readExistingSecret`, `readSecretKey` | `""`, `db-read-url` | Optional pre-created reader DSN Secret/key. No inline read password. |
| `rabbitmqCluster.{enabled,name,retainedSpec}` | **false** | Migration-only retained CR with Helm keep + Argo `Prune=false,Delete=false`; requires existing operator and explicit retain mode. |
| `rabbitmq.enabled`, `rabbitmq.auth.*` | **false** | Deprecated: retain an old subchart only; do not provision a new broker. Preserve its full old values. |
| `externalRabbitmq.*` | — | Deprecated/unused by the API; no broker credentials mounted. |
| `keycloakx.enabled` | `false` | Bundle Keycloak; see the subchart's values for `ingress`, `database`, `command`. |
| `keycloakConfigCli.{enabled,url,adminUser,adminPassword,existingSecret}` | off | Job that creates the realms and console clients from `auth.*` and `api.selfUrls`. |
| `seed.enabled`, `seed.platformConfiguration`, `seed.billingConfiguration` | on | First-run configuration documents (below). |

Everything else is in `values.yaml` with comments.

Local regression matrix (Helm, Compose config and actual Ansible migration gates
against mocked reads; no live resources): `python3 deploy/tests/test_durable_jobs.py`.
Run after fetching chart dependencies; requires Helm, Docker Compose, PyYAML,
Jinja2 and `ansible-playbook` on PATH. It covers broker-free defaults, explicit
legacy retention, optional-reader compatibility, and pre-apply refusal of invalid
worker/replica settings, unknown/RBAC errors and old Argo source formats.

## Multiple replicas (preview)

Keep one API replica in production. Replicas share durable jobs through PostgreSQL.
Server creates, rebuilds, server images and load balancer creates can resume on
another pod. An image import from a URL cannot. Write rate limits apply per pod.

Replicas stop issuing changes if they lose the lease for a Proxmox firewall,
network, cluster load balancer or RustFS policy update. A provider task already
accepted may finish. Customer images, disk imports, ISOs and template updates
share one upload slot per Proxmox provider. An unresolved ISO copy keeps that
slot blocked. Mail template seeding runs in one transaction and preserves
operator edits. Drain older replicas before relying on these guarantees.

[`values-ha.yaml`](values-ha.yaml) is a preview for three hosts, not a failover
guarantee. It spreads three replicas of each Deployment and three PostgreSQL
instances across hosts. Writes wait for one standby. Use an API image that reads
`PROXCLOUD_DB_PEER_TIMEOUT` and a CloudNativePG operator that supports
`failoverQuorum`. The chart does not change the operator or Kubernetes timers.

When overriding `cnpg.instances`, count the primary too. With `dataDurability:
required` and no external standby names, Helm rejects a synchronous standby
count greater than or equal to the instance count. Before returning to one
instance, remove the synchronous policy and verify that PostgreSQL has stopped
waiting for standbys. A successful render cannot confirm live replication.

On an existing Kubernetes cluster, pass `-f values-ha.yaml` **before** the site's
values. `haPreview` alone does not configure replicas. Use a dedicated namespace,
three distinct machines with truthful `kubernetes.io/hostname` labels, independent
storage, cert-manager and two CloudNativePG operator pods on different hosts with
a disruption budget. Configure the site's ingress or Gateway to drop unreachable
backends within two seconds for API, consoles **and sign-in**. Never retry a write
already sent to a backend. Keep long-lived API streams open.

For a CloudNativePG operator managed separately from this chart, apply these
values to the operator's Helm release. If the operator is bundled, set the same
values under `cloudnative-pg`. The HA profile already sets the HTTP/2 variables
on the database instances. Do not shorten the primary's fencing lease or change
the Kubernetes node timers on an existing cluster for this preview.

```yaml
additionalArgs: ["--leader-lease-duration=6", "--leader-renew-deadline=4"]
additionalEnv:
  - {name: HTTP2_READ_IDLE_TIMEOUT_SECONDS, value: "3"}
  - {name: HTTP2_PING_TIMEOUT_SECONDS, value: "3"}
```

**Time:** you own the machines, so keep their clocks synchronised (NTP) and let
the time daemon step the clock at any time, not only after it starts (chrony:
`makestep 1 -1`). A paused or resumed VM is otherwise corrected only slowly. When
clocks differ by a minute or more, Keycloak replicas stop being ready (`Unable to
check the cluster health because no coordinator has been found`, readiness 503)
and sign-ins and token requests answer 500 until the clocks are right.

The preview does not enable Keycloak. With `keycloakx.enabled=true`, configure
its own PostgreSQL database, bootstrap credentials and `keycloakx.ingress` or
`keycloakx.httpRoute` separately. Three pods use JDBC discovery, required host
spread and a disruption budget. Preserve both `keycloakx.args` when supplying
site options: they cap each pool at 30 and disable asynchronous session commits.

For a private CSI gateway, supply a fixed address from a site load balancer that
honours `externalTrafficPolicy: Local`, and set `api.csiGateway.allowedCIDRs` to
the actual caller networks. The optional `api.csiGateway.service.loadBalancerClass`
selects that controller when creating the Service; Kubernetes does not let you
change the class in place. Keep the old host in `api.csiGateway.extraHosts` while
moving controllers. No public HTTP route should point at the gateway listener.

The preview sets `PROXCLOUD_DB_PEER_TIMEOUT=10s` and `PROXCLOUD_DB_MAX_CONNS=20`
unless supplied in `api.extraEnv`. The latter must be a single literal string
from `"1"` to `"10000"` and takes precedence over `pool_max_conns` even in a
Secret's DSN. Use an API image with the [matching lock pools](../../../docs/configuration.md#postgresql-required).
With CNPG enabled, Helm rejects configured pools above one primary's quoted
`cnpg.parameters.max_connections`. Three API pods use up to 3 × (20 + 24 lock
connections) = 132; a 25% rollout surge rounds up to a fourth pod. For safety,
the check charges every bundled Keycloak replica another 30 even if its database
is elsewhere. External issuers and external PostgreSQL need separate sizing.
This is not a live check: leave room for reserved slots, terminating pods, jobs,
readers and other clients, and verify the actual server limit and quorum.

## Datastores

**PostgreSQL** (required): a CloudNativePG `Cluster` (default; set
`cnpg.installOperator=true` to bundle the operator too, but on a fresh cluster its
webhook may not be ready for the first apply, so re-run the install), the
bitnami subchart (`postgresql.enabled=true`, `cnpg.enabled=false`), or
`externalPostgresql.*`. The api reads one DSN (`PROXCLOUD_DB_URL`) that the chart
builds into its Secret or takes whole from `api.existingSecret` /
`externalPostgresql.existingSecret`. `cnpg.keycloak` adds a role and database
for the bundled Keycloak.

**Optional backups**: the published chart 0.19.1 silently ignores `cnpg.backup`.
In this checkout, `cnpg.backup.enabled` adds S3 base backups and WAL archiving
with the platform's pinned Barman Cloud plugin. Supply an existing credentials
Secret, not S3 credentials in values. `cnpg.backup.alerts.enabled` separately
opts into Prometheus Operator rules for stale or failed base backups. See the
[backup and restore runbook](../../../docs/portal-database-backup.md).

**Optional reader**: `PROXCLOUD_DB_READ_URL` serves history/metrics reads only.
Missing/empty means primary fallback; a configured reader failure returns 503 for
those reads. `cnpg.statusReadReplica` explicitly opts into `-ro` generation, never
by default. With `api.existingSecret`, supply the optional `db-read-url` yourself;
its key reference is optional for backward compatibility. A separately configured
`externalPostgresql.readExistingSecret` key is required. Seed jobs, durable queue
operations and financial reads/writes always use `PROXCLOUD_DB_URL`.

**RabbitMQ is not an application dependency.** Broker toggles are deprecated and
default false. Retain only an **existing** broker for migration, and never delete
its historical data as part of this upgrade. See [Upgrading](#upgrading).

The bitnami PostgreSQL subchart is a convenience for small installs: its image is
moving `bitnami/postgresql:latest`. Pin your own image or use CloudNativePG for
anything that lasts. The old RabbitMQ subchart remains for explicit legacy
retention compatibility, not as a fresh-install dependency.

Scheduler and debug gates default false; durable workers still process existing
jobs. Current source provisions a dedicated mail outbox and offers separate opt-in
enqueue paths for savings reminders/expiry, project invites and approved
validations. These producer flags default off and **do not enable SMTP dispatch**;
the application does not start the durable SMTP dispatcher. Do not interpret
billing-worker readiness or an outbox row as proof of delivered mail. Existing
non-outbox mail paths and the external billing HTTP contract remain separate.

## Identity

The API is a resource server for up to three OIDC realms (`auth.main`,
`auth.admin`, `auth.adminApi`); `ui` signs in against `main`, `admin` against
`admin`. Any user who signs in to the operator realm through the operator
client is a platform operator, so keep that realm to your staff.

Issuers are never derived: tokens carry the URL the browser used, so set
`auth.*.issuer` to Keycloak's public URL and, when pods cannot reach it,
`auth.*.discoveryUri` to the in-cluster Service.

`keycloakConfigCli.enabled` runs a post-install/post-upgrade Job that creates the
customer realm (registration and email-as-username on) and the PKCE clients with
the right redirect URIs, and adds clients to an existing realm such as `master`.
In the customer realm it also creates `proxcloud-mcp`, the public client MCP
agents sign in with (PKCE always, redirects only to `http://127.0.0.1` and
`http://localhost`, no password grant).
It never deletes clients it does not manage. With `auth.sso.enabled` it also
writes the customer realm's sign-in rules from `files/keycloak-sso.json` (the
flows `proxcloud first login`, `proxcloud post login` and `proxcloud reset
password`, a fixed address, optional names) and never deletes an identity
provider or an authentication flow. `realmImport.json` is the
alternative: your own realm export, in the Secret `<fullname>-realm-import`.

The bundled Keycloak writes one public address into its links, that of a password
reset mail too, whatever host a request names. The chart takes it from
`auth.*.issuer` and hands it over in the ConfigMap `<release>-keycloak-hostname`
(`keycloakx.extraEnvFrom`; keep that entry in your own list). A `--hostname` in
`keycloakx.command` or `args`, or a `KC_HOSTNAME` in `extraEnv`, takes its place.
Without any of them the render stops. So it does when the issuers name different
hosts: pin one with `--hostname=https://<issuer host>` and
`--hostname-backchannel-dynamic=true`. Two public hosts for one Keycloak need
`--hostname-strict=false` in your own `keycloakx.command`, and then an edge that
sets `X-Forwarded-Host` itself and never passes on what a client sent.

With `keycloakx.enabled`, the chart mounts the `proxcloud` login theme
(`files/keycloak-theme`, ConfigMap `<release>-keycloak-theme`) into Keycloak and
the Job selects it on every realm it writes. It is Keycloak's `keycloak.v2` pages
with one stylesheet, a logo and two texts; no page template is copied. The
chart's `keycloakx.extraVolumes` and `extraVolumeMounts` carry the theme, and the
two go together: your own replace the chart's whole, and your own `extraVolumes`
without `extraVolumeMounts` leaves the chart's mount without its volume, which
Kubernetes refuses. Set both, with the theme's entries in them or, in their place,
your own theme mounted at `/opt/keycloak/themes/proxcloud` (admin docs, Login
branding); never the two, Kubernetes refuses two mounts on one path.

## First-run seed

A fresh database needs a platform and a billing configuration document before
the billing and project endpoints work. With `seed.enabled` (default) a
post-install/post-upgrade Job writes `seed.platformConfiguration` and
`seed.billingConfiguration` (the same documents as `deploy/seed/`), each only
while its table is empty. Later edits in the operator console or by
`deploy/seed/seed-operator.py` are never overwritten. Change the base currency
before the first install with `--set seed.billingConfiguration.baseCurrency=EUR`.

## Exposure

Per-component Ingress or Gateway API HTTPRoutes. The management port (`:8081`:
probes, billing callbacks, and the unauthenticated job triggers when
`api.jobs.debugTriggers` is on) stays cluster-internal; never route to it.

The API host carries long-lived connections and uploads, so its edge needs three
things. Idle timeouts long enough for the VNC console's WebSocket: the Ingress
template sets nginx-ingress read and send timeouts of 3600 s, and
`gateway.timeouts` is unset on purpose. Room for uploads: ISO chunks of 32 MiB
for up to 5 minutes each, and a bucket object or a server disk (up to 200 GiB)
in one request of up to an hour. The Ingress template sets no body limit and no
request buffering for ingress-nginx; Traefik ends a request after 60 s unless
`transport.respondingTimeouts.readTimeout` of its entry point is raised (3660s).
And no buffering of `text/event-stream` answers (the MCP endpoint
`/mcp` and the event stream `/api/v1/events/...`): such an answer stays open
and events are written into it as they happen, so a client waits for an event
that sits in a buffer (an MCP connect: 60 s measured behind nginx with
buffering on and HTTP/1.0 to the API).
The API marks these answers `X-Accel-Buffering: no`, which nginx obeys; where a
proxy or CDN ignores the header, turn response buffering off for the API host
(see the note at `api.ingress` in `values.yaml`). Only nginx's handling of the
header is tested; whether a particular ingress controller, Gateway or CDN
honours it has not been tested here.

**Managed object storage is egress from the API pod, not ingress.** When the
managed-services platform's `spec.objectStore` is enabled, the API pod must
resolve `s3.<site>` to the store gateway address (the pod's DNS server, the
cluster resolver, must know it) and reach that address on TCP 443 (tenant S3),
9443 (tenant store admin) and 9444 (internal store admin); the pod's source
address must be in `spec.objectStore.adminSources` (default
`spec.seed.apiSources`). The chart adds no NetworkPolicy or `hostAliases` for
this: the site's own DNS and routing must carry it. Rules, the Check rows and
the error an install shows are in
[`docs/managed-object-storage.md`](../../../docs/managed-object-storage.md#network-and-dns).

## Upgrading

**Back up the portal database before you upgrade to 0.20.0.** The first start of the 0.20.0 API changes a table,
and an older API then exits at startup (`mail outbox schema unavailable`). Putting the old chart or image back is
not enough: see [Going back from 0.20.0](#going-back-from-0200).

Wait for all native rating workers and admin API replicas to finish upgrading before changing
[price plan assignments](../../../docs/billing.md#price-plans-and-price-plan-rules). Older versions can drop
the start time of an assignment and charge for usage before it began.

**If portal backups are enabled, do not switch to the published chart 0.19.1.**
Keep a chart that supports backups and your `cnpg.backup` values. Before upgrading,
[check the target render](../../../docs/portal-database-backup.md#enable-backups).
Afterward, [verify fresh WAL and a new completed base backup](../../../docs/portal-database-backup.md#verify-the-first-backup-and-monitor-freshness).

**Read [the migration runbook](../../../docs/postgres-jobs-migration.md) first.**
Existing Helm upgrades fail rendering without explicit `jobsMigration.mode=retain`
or `cutover`, stopped producers/consumers, recorded queue drain/reconciliation and
snapshot evidence. Do not treat `rabbitFanout=false` as a drain proof. Legacy
messages lack the original billing cutoff; replaying them at today's time is unsafe.

Before omission, protect the **live** RabbitmqCluster with Helm keep and Argo
`Prune=false,Delete=false`. For Helm you must also do a **retained-release transition**:
first stage annotation-only retention with the **old chart reference/API image**,
then keep the exact old CR/name/spec enabled in new-chart retain mode after old
work is reconciled/stopped. Confirm the stored release
manifest contains `helm.sh/resource-policy: keep`, and only then omit it in cutover
mode with `retentionPrepared=true`. A live-only annotation is not sufficient for
Helm's previous-manifest comparison. ArgoCD installer upgrades require the live
prune/delete protection before stage 40 applies anything; it never auto-patches
or removes a broker/PVC. An old Bitnami subchart needs its separate manual
child-resource retention plan before omission.

```sh
helm dependency build deploy/charts/proxcloud
# migration-values.yaml: reviewed retain/cutover decision + evidence; keep old secrets.
helm template proxcloud deploy/charts/proxcloud -n proxcloud --is-upgrade -f my-values.yaml -f migration-values.yaml
helm upgrade proxcloud deploy/charts/proxcloud -n proxcloud -f my-values.yaml -f migration-values.yaml --wait
```

Do not blindly `--reuse-values`: it may carry a true fanout flag or old broker
toggle. Supply the same encryption/database keys and review saved values. Even a
broker-free existing release must explicitly record its no-legacy state for the
first upgrade. Retain migration values for later upgrades. Keycloak-config-cli and
seed Jobs preserve existing records. Restart port-forwards after pod replacement.

### Going back from 0.20.0

These commands are for the chart's own CloudNativePG database, with the release `proxcloud` in the namespace
`proxcloud`. With an external or bundled Bitnami database, use its own backup and restore.

**Before the upgrade**, close the portal's address to everybody but the operators, start no migration, and wait until no server create, import,
migration or load balancer build is open (the consoles show such a load balancer as being built). One that is open in the dump would run a second time after the restore, as soon as the old API starts and also with the
jobs off, and take an address that somebody else has by then. This has to show no row:

```sh
pg=$(kubectl -n proxcloud get cluster.postgresql.cnpg.io proxcloud-pg -o jsonpath='{.status.currentPrimary}')
open_creates() {
  kubectl -n proxcloud exec -i "$pg" -c postgres -- psql -d proxcloud <<'SQL'
SELECT kind, key, state, next_at FROM durable_job WHERE state IN ('pending', 'running')
   AND kind IN ('pve.server.create/v1', 'pve.server.import/v1', 'pve.migration/v1');
SQL
}
open_creates
```

Then dump the database and read the whole file back, and upgrade before you let customers in again. Keep the dump private and off the
cluster: it holds what the portal holds.

```sh
(umask 077; kubectl -n proxcloud exec "$pg" -c postgres -- pg_dump -Fc -d proxcloud > portal-before-0.20.dump)
kubectl -n proxcloud exec -i "$pg" -c postgres -- pg_restore -f /dev/null < portal-before-0.20.dump && echo readable
```

**While 0.20.0 still runs**, keep customers out and finish what an older version cannot. Skip what your site never used:

- drain [connected networks](../../../docs/cloud-integration.md#going-back-to-an-older-version) at every location;
- let [coding tasks](../../../docs/coding-tasks.md#going-back-to-an-older-version) and
  [Buildpacks builds](../../../docs/github-app-registration.md#before-you-go-back-to-a-portal-version-without-buildpacks) end;
- prepare [mail apps](../../../docs/cloud-integration.md#going-back-to-an-older-portal),
  [load balancer HTTP rules](../../../docs/cloud-integration.md#close-the-offer-or-roll-back) and
  [new Proxmox servers](../../../docs/metal-hosts.md#before-you-go-back-to-an-older-version).

None of these replaces the dump. Without a dump from before the upgrade there is no way back.

Before stopping the API, render the previous chart in upgrade mode with the values saved before the upgrade,
plus the reviewed `migration-values.yaml` from the forward upgrade. Use the same files and job switches when
you deploy it. Do not proceed if the render fails.

```sh
previous_chart=./proxcloud-0.19.1.tgz  # use the chart you are restoring
previous_values=./values-before-0.20.yaml
helm template proxcloud "$previous_chart" -n proxcloud --is-upgrade \
  -f "$previous_values" -f migration-values.yaml \
  --set api.jobs.schedulerEnabled=false --set api.jobs.maintenanceEnabled=false >/dev/null
```

Before stopping the API, stop each server with a customer ISO attached and use **Eject ISO**, including for rescue.
This works with the offer closed. If a server still boots from ISO after the restore, [check its boot disk and CD
slots in Proxmox](../../../docs/customer-iso.md#going-back-to-019). Do not use **Rebuild**: it replaces the disk.

To go back, stop the API, replace the database with the dump, then deploy the old version. **This deletes the
database of now**: what was made or changed after the dump is missing from the restored portal, while servers,
volumes and other resources stay on Proxmox. Dump it first under another name if you may need it. Start the API with
`api.jobs.schedulerEnabled: false` and `api.jobs.maintenanceEnabled: false`, keep customers out, and run the first
services sync by hand before you turn the jobs on and let them in:
[after a restore of an older database](../../../docs/portal-database-backup.md#after-a-restore-of-an-older-database)
says what it brings back and what it cannot. That sync comes after the steps for
[addresses](#addresses-after-going-back).

The sync of 0.19.1 also keeps the servers of a project that was deleted after the dump, and the portal charges for them. Its
log then says `pool 'pc-<project id>' does not exist`. Make sure that the project was deleted, create the empty pool as root on a
Proxmox node with `pvesh create /pools --poolid pc-<project id>`, and run the sync again before you turn the jobs on. Then
[delete the project again](../../../docs/portal-database-backup.md#what-was-deleted-after-the-backup).

If customers have [gateway servers](../../../docs/cloud-integration.md#networks-with-the-customers-own-gateway),
keep the node rules in place. Do not attach or detach their public addresses on v0.19.1. That version can
restrict forwarding on the private card. After returning to v0.20, stop and start each affected gateway
through the portal to restore its filter.

Define `open_creates` from the top of this section again if this is another shell. Then stop the API, save the address table and restore:

```sh
addresses() {
  kubectl -n proxcloud exec -i "$pg" -c postgres -- psql -d proxcloud -At -F ' ' <<'SQL'
SELECT doc->>'serviceId', doc->>'networkId', doc->>'ip', doc->>'projectId', doc->>'serverId', doc->>'nic'
  FROM "pvePublicIp" ORDER BY 1, 2, 3;
SQL
}
kubectl -n proxcloud scale deploy/proxcloud-api --replicas=0
kubectl -n proxcloud wait --for=delete pod -l app.kubernetes.io/component=api --timeout=20m
pg=$(kubectl -n proxcloud get cluster.postgresql.cnpg.io proxcloud-pg -o jsonpath='{.status.currentPrimary}')
addresses > addresses-0.20.txt             # of 0.20.0: look that it is not empty before you go on
kubectl -n proxcloud exec -i "$pg" -c postgres -- \
  pg_restore --clean --if-exists --create --exit-on-error -d postgres < portal-before-0.20.dump
open_creates                               # of the dump: has to show no row
addresses | diff addresses-0.20.txt -      # see "Addresses after going back"
```

**If `open_creates` shows a row, do not start the old API yet**, on any replica. Look in Proxmox
whether the server was made after the dump, then stop these creates in the restored database:

```sh
kubectl -n proxcloud exec -i "$pg" -c postgres -- psql -d proxcloud -v ON_ERROR_STOP=1 < deploy/scripts/stop-creates-of-restored-dump.sql
```

The old API then ends their jobs and makes nothing. The sync lists the servers that were made. An entry that still says it is being built leaves the
list after a day. A half-copied import can be left in the pool `proxcloud-migration`: remove it in Proxmox once you know that nobody needs it.

**Still before the old API starts, put the load balancers on hold and compare their VMs**:
[load balancers after a restore](../../../docs/portal-database-backup.md#load-balancers-after-a-restore). Both job switches
off and a closed portal address do not stop them. The gateway for customers' clusters listens as soon as the API runs, their controllers
call it every 30 seconds, and 0.19.1 would then give a Service an address that another VM has. Its first sync would remove the VMs of a pair that were
replaced after the dump, and build a missing one with a private address that is in use. On hold, none of this happens.

Start the old version:

```sh
helm upgrade proxcloud "$previous_chart" -n proxcloud \
  -f "$previous_values" -f migration-values.yaml \
  --set api.jobs.schedulerEnabled=false --set api.jobs.maintenanceEnabled=false
```

If Argo CD deploys the release, first switch its automatic sync off, or it starts the API again during the
restore. Then, in place of `helm upgrade`, set the chart version and the image tags of the Application back and
switch the sync on again:

```sh
kubectl -n argocd patch application proxcloud --type merge -p '{"spec":{"syncPolicy":{"automated":null}}}'
# restore as above, then edit spec.source.targetRevision and the image tags
kubectl -n argocd edit application proxcloud
kubectl -n argocd patch application proxcloud --type merge -p '{"spec":{"syncPolicy":{"automated":{"prune":true,"selfHeal":true}}}}'
```

If portal backups are enabled, do not go back to the published chart 0.19.1, which leaves them out. If Vault
is recorded, do not go back to a release before 0.20.0: a database restore alone does not roll Vault back
([Vault recovery](../../../docs/vault-continuity.md#starting-a-recovery-case)). This procedure was not run
against a live portal.

#### Addresses after going back

**A release before 0.20.0 gives addresses out twice after a restore**, private ones as well as public ones. It gives out the lowest
address that its own table calls free, and does not look at Proxmox. The table of the dump is wrong in two ways: an address taken
after the dump is missing, and one that changed hands since still belongs to its old project or VM. The second kind looks right until the
old project is deleted again: that frees the address while another customer's VM has it.

So no server, load balancer, cluster or public address may be made from the first start of the old version until the last comparison below
is clean. The balancers of customers' clusters take addresses by themselves: they stay
[on hold](../../../docs/portal-database-backup.md#clusters-on-hold) until then. Save the table of 0.20.0 once its API has stopped, and compare it with the restored one before the old API starts.

`addresses` in the commands above does both. Its columns are provider, network, address, project, VM number and network card. In place of a number, `lb:` stands for the public address of a
load balancer pair, `k8s:` for the addresses of a Kubernetes cluster, and the card `mail-hold` or `dns-hold` for an address that nobody may get yet.

1. Check `addresses-0.20.txt` against Proxmox: the `ip=` of `ipconfig0` is the address of `net0`, that of `ipconfig1` of `net1` and so on, for
   every VM, load balancer VMs included. The VM's pool has to be that of the project (`pc-<project id>`), and the card's bridge the network. The shared
   public address of a load balancer pair is in the ip filter of its public card. Add what is missing. If you no longer have the database of 0.20.0, make the whole list from Proxmox.
2. Every line with `<` is an address that the restored portal does not know, or gives to the wrong project, VM or card. An address with a `<` and a `>`
   line is such a wrong owner: **do not take it for reserved.** Note all `<` addresses.
3. Start the old API and, before the first sync, add each noted public address, held ones too, to `exclude` of **every** public network of every provider whose
   range it is in, and not only of the network in its line. 0.19.1 looks at one network at a time: if the range was moved to another bridge or provider after the dump, the
   restored settings still give the address out on the old one. Add each address by itself: `exclude` takes no ranges, and the portal ignores one there. This lists the networks, and has to show `t` in the last column of every row once you have saved them:

   ```sh
   public_networks() {  # the noted addresses, one on each line
     kubectl -n proxcloud exec -i "$pg" -c postgres -- psql -d proxcloud -v ON_ERROR_STOP=1 -v ips="$(paste -sd, "$1")" <<'SQL'
   SELECT ip, s.id AS provider, s.doc->>'name' AS name, n->>'id' AS network, n->>'cidr' AS cidr, coalesce(n->'exclude', '[]') ? ip AS excluded
     FROM "externalService" s, string_to_table(:'ips', ',') ip,
          jsonb_array_elements(CASE jsonb_typeof(s.doc#>'{config,network,publicNetworks}') WHEN 'array' THEN s.doc#>'{config,network,publicNetworks}' END) n
    WHERE n->>'cidr' <> '' AND ip::inet <<= (n->>'cidr')::inet ORDER BY 1, 2, 4;
   SQL
   }
   public_networks noted-public.txt
   ```

4. 0.19.1 has no such setting for a private address. Keep the customer of that network out until the VM is replaced or removed, or upgrade
   to 0.20.0 again, whose sync reserves the addresses it finds.
5. After the sync, and again after the last project from after the dump [is deleted](../../../docs/portal-database-backup.md#what-was-deleted-after-the-backup),
   repeat the comparison. Each `<` line has to be excluded or dealt with as in step 4. Then end the
   [hold of the clusters' load balancers](../../../docs/portal-database-backup.md#clusters-on-hold), sync, and compare a last time. Only then let customers in.

If two VMs have the same address already, change one of them first. Take an address out of `exclude` only when its VM is gone or the portal
lists it under the right project, VM and card. For a held address, see [mail apps](../../../docs/cloud-integration.md#going-back-to-an-older-portal) and
[reverse names](../../../docs/cloud-integration.md#reverse-names-of-released-addresses).

#### Databases after going back

The restore does not change the databases on the database cluster. After going back to 0.19.1:

- A database parameter or backup schedule that was set or changed on 0.20.0 may stay when it is removed,
  although the portal reports success. First save it with another value and then remove it, or remove the key
  from the database's Argo CD Application with `kubectl`.
- An address that is added to **Allowed CIDRs** on the older release can be dropped again after the next
  upgrade. Check the lists then.

## Uninstalling

Uninstall is **not** a migration step. Back up data, inspect release-managed CRs
and their deletion policies, and follow a separately approved teardown plan.
Deleting a RabbitmqCluster or namespace may cascade to its children/PVCs; a keep
annotation is not protection against explicit Kubernetes deletion. Do not run a
blanket PVC delete or namespace delete as part of this upgrade. Reinstalling over
kept PostgreSQL volumes needs the same database credentials and encryption key.

## Layout conventions

- Templates are grouped by component directory (`templates/api`, `templates/web`,
  `templates/gateway`, `templates/keycloak`, `templates/cnpg`, `templates/rabbitmq`);
  the two SPAs render from one ranged template.
- Every object is named `<fullname>-<component>` and carries the standard
  `app.kubernetes.io/*` labels with `component` set accordingly.
- Kamaji managed Kubernetes needs a prepared management cluster outside this
  chart (`deploy/mgmt-cluster/`, [`docs/managed-k8s.md`](../../../docs/managed-k8s.md)).
