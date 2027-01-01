# Monitoring ProxCloud

## Switch it on

Operator metrics, [traces](#traces) and [project metrics](api.md#project-metrics)
are independent and off by default. Use your own Prometheus and OTLP collector.
For operator metrics, make a bearer in a private directory. It must not include
an ending newline, even in a Kubernetes Secret:

```sh
umask 077
token_dir=$(mktemp -d) || exit 1
openssl rand -hex 32 | tr -d '\n' > "$token_dir/token"
test "$(wc -c < "$token_dir/token")" -eq 64 || exit 1
```

Keep the token in your secret manager. Never put it in a values file, a command
argument or a log. For manual scrapes, copy it securely into Prometheus's
`credentials_file` (mode `0600`, owned by the scraper).

### Helm

1. In the release namespace, create the token Secret. Supply your own server
   certificate and key. The certificate must name `<metrics-service>.<namespace>.svc`,
   for example `proxcloud-metrics.proxcloud.svc` for release `proxcloud` in
   namespace `proxcloud`. Prometheus must trust its issuer.

   ```sh
   kubectl -n proxcloud create secret generic scrape-token --from-file=token="$token_dir/token"
   kubectl -n proxcloud create secret tls scrape-tls --cert=tls.crt --key=tls.key
   ```

2. Add the parts you need to your site values. Replace the namespace and pod
   selectors with those of your scraper. Both selectors in one peer must match.
   An empty `from` list admits no scraper. Use a network plugin that enforces
   NetworkPolicy and check other policies: any one can grant access.

```yaml
api:
  metrics:
    enabled: true
    existingSecret: scrape-token
    tlsSecret: scrape-tls
    from:
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: monitoring}
        podSelector:
          matchLabels: {app.kubernetes.io/name: prometheus}
    serviceMonitor:
      enabled: true
      labels: {release: monitoring}
  tracing:
    endpoint: https://collector.example.org:4318
    headersSecret: collector-headers
    caSecret: collector-ca
    sampler: parentbased_traceidratio
    samplerArg: "0.1"
  projectMetrics:
    enabled: true
```

3. For traces, set the collector's base URL. Create `collector-headers` with
   key `headers` ([OTLP header format](configuration.md#operator-traces)) and
   `collector-ca` with key `ca.crt` (PEM), or omit the respective settings if
   you need no headers or the system already trusts the collector.
4. Follow the chart's [upgrade procedure](../deploy/charts/proxcloud/README.md#upgrading)
   with your updated values. The separate headless Service exposes each pod as
   a target. With Prometheus Operator, install the ServiceMonitor CRD first and
   match the monitor's namespace and labels to your Prometheus selectors. The
   monitor reads the bearer from the same Secret, verifies the Service name
   over TLS and limits each scrape to 20,000 samples. Without the Operator,
   omit `serviceMonitor` and [scrape each replica](#scrape-each-replica) using
   the Service endpoints and `tls_config.server_name` set to that name.
5. In Prometheus **Targets**, check that every ready API pod is **UP** and
   that `proxcloud_build_info` returns `1` for each. A timeout usually means
   the scraper does not match the peers. No targets? Check the monitor selectors.

### Docker Compose

1. In `deploy/compose`, create `metrics.env` (mode `0600`) with just the
   bearer setting. Do not share `docker compose config` output: it prints
   the contents of `metrics.env` and `otel.env`.

   ```sh
   (umask 077; set -C; { printf 'PROXCLOUD_METRICS_TOKEN='; cat "$token_dir/token"; printf '\n'; } > metrics.env)
   ```

2. Set `METRICS_ADDRESS` in `.env` to a private IPv4 address on this host.
   Restrict TCP 9464 to Prometheus at the upstream or Docker forwarding
   firewall. Set `METRICS_TLS_DIR` to an existing absolute directory with
   `tls.crt` and `tls.key`, readable by API UID 10001. TLS is required. The
   certificate must have the DNS name or IP address Prometheus uses in its
   subject alternative names. Append `:compose.metrics.yaml` to the existing
   `COMPOSE_FILE` in `.env`. Do not expose this port through Traefik.
3. For traces, create `otel.env` (mode `0600`) with one setting per line,
   starting with `OTEL_EXPORTER_OTLP_ENDPOINT=https://collector.example.org:4318`.
   Add [headers and sampling settings](configuration.md#operator-traces) as
   needed and append `:compose.otel.yaml` to `COMPOSE_FILE`. For project
   scrapes set `PROJECT_METRICS_ENABLED=true` in `.env`; no overlay is needed.
4. Run `./proxcloud-up.sh install` again to apply the changes. Use the
   [scrape example](#scrape-each-replica) with this host's private target on
   port 9464, the token file and the issuing CA. Reload Prometheus and check
   that `up{job="proxcloud-api"}` and `proxcloud_build_info` both return `1`.

### Rotate, disable or roll back

- **Bearer:** generate a fresh token. On Kubernetes create a new Secret and
  change `api.metrics.existingSecret` in the release. This rolls the API pods
  and updates the ServiceMonitor. On Compose replace the token in `metrics.env`
  (mode `0600`) and recreate the API with `docker compose up -d --no-deps --force-recreate api`.
  Update the credentials file and reload any manually configured Prometheus.
  Expect a gap of a scrape or two while the two sides switch tokens.
- **Server certificate:** update the TLS Secret in place or replace both files
  in the mounted directory. Keep the same names. No restart is needed; allow
  time for the Secret to propagate and for the [next certificate check](#configure-the-api).
- **Off:** remove the corresponding values from your Helm values and upgrade
  without reusing old overrides. For Compose remove the corresponding filename
  from `COMPOSE_FILE` and its settings from `.env`, then rerun `./proxcloud-up.sh install`.
  Remove manual scrape jobs. Turning off project metrics does not revoke tokens.
- **Earlier build:** switch off first, then use the normal upgrade procedure
  with the earlier compatible v0.20 build. It ignores project metrics data
  and does not accept `metrics` tokens. Do not drop tables or bypass the
  [database rollback checks](../deploy/compose/README.md#upgrade) for older releases.

## Operator metrics

Each API replica can serve Prometheus text metrics at `GET /metrics` on a
separate private listener. The application and management ports do not serve
this endpoint. With no metrics address, the API starts no listener, creates no
operator registry and runs no monitoring queries. This setting does not affect
usage metering or billing.

### Configure the API

Restrict the port to your scraper. Never route it through the public proxy or
ingress. Give each replica a certificate valid for the name Prometheus uses to
reach it. Generate a random bearer (for example, with `openssl rand -hex 32`)
and store it in your secret manager. Give the API the token alone, without the
`Bearer ` prefix. Give Prometheus the same value in a file readable only by the
scraper.

| Environment variable | `application.yml` | Value |
|---|---|---|
| `PROXCLOUD_METRICS_ADDR` | `proxcloud.metrics.addr` | Private bind address and port, for example `:9464` on a network restricted to the scraper. Empty disables metrics. |
| `PROXCLOUD_METRICS_TOKEN` | `proxcloud.metrics.token` | Required with the address. At least 32 characters without whitespace. |
| `PROXCLOUD_METRICS_TLS_CERT` | `proxcloud.metrics.tls-cert` | PEM certificate chain file. |
| `PROXCLOUD_METRICS_TLS_KEY` | `proxcloud.metrics.tls-key` | PEM private key file. |

Set both TLS files or neither. With TLS, the minimum version is 1.2. The API
checks for renewed files on handshakes at most once per minute. A bad initial
pair stops startup; a bad renewal leaves the last working pair in use. Without
TLS, the API warns at startup because the bearer crosses the network in clear
text. Use plain HTTP only on an isolated network. Restart the API after
changing settings, including when rotating the token or clearing the address.

### Scrape each replica

Use a separate target per replica, not a load-balanced address. Counters and
histograms belong to the process that handled the work. For example:

```yaml
scrape_configs:
  - job_name: proxcloud-api
    scheme: https
    metrics_path: /metrics
    scrape_interval: 30s
    scrape_timeout: 10s
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/proxcloud/token
    tls_config:
      ca_file: /etc/prometheus/proxcloud/ca.pem
    static_configs:
      - targets: ["api-1.example.com:9464", "api-2.example.com:9464"]
```

Replace the targets and CA file with yours. Keep certificate verification on.
Check that `up{job="proxcloud-api"}` is `1` for every target. A `401` means
the bearer is missing or incorrect. Other paths and methods return `404`.
Each listener allows two concurrent scrapes with a ten-second timeout. Scrapes
read local data only; they never call a provider or query the database.

### Series

| Metric | Type | Labels and meaning |
|---|---|---|
| `proxcloud_build_info` | Gauge | `version`, `goversion`; always `1`. |
| `proxcloud_http_requests_total` | Counter | `method`, `route`, `status` (response class such as `2xx`), `via` (`http` or `mcp`). |
| `proxcloud_http_request_duration_seconds` | Histogram | `method`, `route`. Excludes event streams and `101` upgrades. |
| `proxcloud_http_requests_in_flight` | Gauge | Open application requests. An internal MCP dispatch does not add a second request here. |
| `proxcloud_db_up` | Gauge | Every 30 seconds a fresh connection has two seconds to connect and run `SELECT 1`. Absent before the first result, then `1` on success or `0` on failure. |
| `proxcloud_db_pool_connections` | Gauge | Primary pool at scrape time, by `state`: `used`, `idle`, `max`. |
| `proxcloud_db_pool_acquire_wait_seconds_total` | Counter | Cumulative wait for successful acquisitions when the primary pool was empty. |
| `proxcloud_upstream_request_duration_seconds` | Histogram | Each attempt, including retries and reading the response. `system` is `pve` or `kubernetes`; `outcome` is `ok`, `4xx`, `5xx`, `network` or `cancelled`. |
| `go_*`, `process_*` | Standard collectors | Go runtime and API process statistics. |

`route` is the matched template, never a URL, ID or query. Unmatched requests
and requests refused before routing (including `401`, `413` and `429`) use
`none`. Unknown methods use `other`. The outer `/mcp` request counts as
`http`; each tool request through the application router counts as `mcp`.
Filter on `via="http"` to count only external requests. Requests that switch
protocols or stream events count even though they have no duration sample.

A full pool can keep callers waiting while `proxcloud_db_up` is still `1`:
the probe does not need a pool slot. Compare `used` with `max` and the rate of
increase in wait time on each replica. For upstream calls, `cancelled` means
the caller cancelled the request. A deadline or other error without a response
status counts as `network`. HTTP duration buckets start at 0.025 seconds,
upstream buckets at 0.05 seconds; both then use 0.1, 0.25, 0.5, 1, 2.5, 10 and
30 seconds.

### Jobs, charges and provider metering

These series show the work that costs money when it stops unnoticed.

| Metric | Type | Labels and meaning |
|---|---|---|
| `proxcloud_scheduled_task_runs_total` | Counter | `task` is the job's name ([catalog](jobs-scheduling.md#job-catalog)). `outcome` is `returned`, `panic`, `timeout` (the run hit its own limit) or `cancelled` (the process was stopping). |
| `proxcloud_scheduled_task_duration_seconds` | Histogram | `task`. Every run, however it ended. Buckets: 0.1, 1, 5, 15, 60, 300 and 900 seconds. |
| `proxcloud_scheduled_task_last_run_timestamp_seconds` | Gauge | `task`. End of the last `returned` run on this replica. |
| `proxcloud_charge_dispatch_failures_total` | Counter | `unit` is `minute`, `hour` or `month`. Charge runs that could not hand over all their work. |
| `proxcloud_durable_jobs` | Gauge | `kind`, `state` (`pending` or `running`). Absent when there is no such job. A kind this version does not know is `other`. |
| `proxcloud_durable_job_oldest_due_seconds` | Gauge | `kind`. How long the oldest job has been due without being taken; `0` when none is due. Only for server, load balancer and image creates and, with native billing, charges. |
| `proxcloud_billing_jobs_dead` | Gauge | Charge jobs that gave up. Native billing only. |
| `proxcloud_provider_info` | Gauge | `provider_id`, `name`, `region`; always `1`. One for each enabled Proxmox provider with compute on. |
| `proxcloud_provider_metering_clock_timestamp_seconds` | Gauge | `provider_id`. The provider's metering clock: the time of the last sample that proved its servers. |
| `proxcloud_provider_unproved_oldest_timestamp_seconds` | Gauge | `provider_id`. The oldest metering clock among its enabled projects whose servers could not be proved. Absent when none waits. |

The scheduled job and charge dispatch series belong to the replica that did the
work. A replica that finds a job's lock taken counts nothing. Use `sum` for the
counters and `max` for the last run, for example
`time() - max(proxcloud_scheduled_task_last_run_timestamp_seconds{task="minutelyCharge"})`.
Each other job's series appear with its first run on a replica. With the
scheduler on, `minutelyCharge` reports a last run of `0` from the start, so a
charge that never runs is visible; with it off and no run, the series is absent.

The job, billing and provider gauges come from the primary database every 30
seconds, with at most five seconds for each reading. Every replica reports the
same facts, so use `max`, never `sum`. A reading that fails removes its series
until the next good one: an absent value is unknown, not zero. The two clocks
exist only on replicas that run the scheduler, and only once a value is stored.
No reading calls a provider, looks at finished jobs, or changes a charge.

| What you see | What it means | What to do |
|---|---|---|
| The last run of `minutelyCharge` is more than five minutes old or `0` | No replica finishes the charge job. | Check that the scheduler is on (`PROXCLOUD_JOBS_SCHEDULER_ENABLED`) and look for `scheduled job` lines in the logs of every replica. |
| `panic` or `timeout` increases | A job crashed or was cut off. Its next run goes on with what is left. | Find the job's name in the log. Repeated timeouts mean that its work does not fit its limit, or that something it calls does not answer. |
| Charge dispatch failures increase | A minute, hour or month was not charged for all billing profiles. | Read the `charge job` error in the log. With native billing the queue is in PostgreSQL, so check the database first; with an external rating service, check that service. |
| The oldest due job gets steadily older | No worker takes this kind of job, or all workers are busy. | Compare `pending` with `running` and check the API's logs and the connection pool. |
| `proxcloud_billing_jobs_dead` is above `0` | Charges were given up. They hold back the customer's invoice. | Repair the cause, then replay each job ([Status, selftest and replay](durable-jobs.md#status-selftest-and-replay)). Never delete one. |
| The metering clock is several minutes old | Samples of the provider fail or the sampler does not run. After 30 minutes its servers are no longer billed, and that time is not billed later. | Check that the API reaches Proxmox, and the runs of `pveStateSync`. |
| The oldest unproved clock is several minutes old | Proxmox answers, but the servers of a project cannot be proved. The same 30 minutes hold for that project alone. | Open the provider in the operator console. It names the projects and the cause, such as a locked VM or an offline node. |

`returned` means only that the job came back. Jobs log the errors they handle,
so a job can return and still have failed at its work. The metering clock is not
proof of a good sample either: the first failed sample of a new provider starts
it too. [Metering staleness](billing.md#metering-staleness) describes the rule.

## Traces

Set `OTEL_EXPORTER_OTLP_ENDPOINT` on the API replicas and restart them to send
traces to an OpenTelemetry Collector or compatible backend that you operate.
Only OTLP over HTTP with protobuf is supported. The API appends `/v1/traces`
to the base URL. Set `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` instead if your
collector uses a different path. Use HTTPS outside loopback; give the API the
collector's CA if it is not in the system trust store, and load authorization
headers from a secret. See [all trace settings](configuration.md#operator-traces).
There is no default collector address.

Each API request starts a trace with a `METHOD route-template` span. The span
records the method, matched route template and response status. The route is
`none` if routing did not select a handler. An MCP tool dispatch runs as a child
of `/mcp`. Event-stream and protocol-upgrade spans end at response headers, not
when the connection closes. Calls to Proxmox or Kubernetes under a recording
span add a child with the method, system and HTTP status when available.
Scheduled sweeps do not create spans.

Each claimed server, load balancer or image create attempt starts its own trace.
The job runs after the API responds, so its trace is not linked to the initiating
request. Request logs retain their existing fields and add a `traceId` when the
request span is recorded. Neither incoming nor outgoing trace context is
propagated across HTTP connections.

Spans do not include raw URLs, addresses, user or resource IDs, names, bodies,
headers, credentials or error messages. The resource has only the service name,
API version and a random instance ID that changes at restart. There is no host,
process or environment metadata.

Every trace is sampled by default. On busy sites start with
`OTEL_TRACES_SAMPLER=parentbased_traceidratio` and `OTEL_TRACES_SAMPLER_ARG=0.1`
(roughly 10% of roots, keeping their children). Check volume and adjust. Export
runs in the background with a bounded queue; when the queue fills, new spans are
dropped rather than delaying requests. The API allows up to five seconds to
flush traces after draining. If the [operator metrics listener](#operator-metrics)
is also enabled, `proxcloud_trace_export_failures_total` counts failed export
batches after retries; it does not count queue drops. The API logs at most one
fixed export-failure warning per ten minutes.

### Receive traces in a Collector

For a Collector next to the API, let it receive OTLP on loopback and check that
batches arrive with the `debug` exporter. Set the API's base endpoint to
`http://127.0.0.1:4318`. For ongoing use, replace `debug` with your backend's
exporter. For a separate Collector, configure an authenticated TLS receiver and
restrict who can reach it.

```yaml
receivers:
  otlp:
    protocols:
      http:
        endpoint: 127.0.0.1:4318
exporters:
  debug:
    verbosity: basic
service:
  pipelines:
    traces:
      receivers: [otlp]
      exporters: [debug]
```

### Forward operator metrics from a Collector

The API does not push metrics over OTLP. A Collector with the Prometheus
receiver can scrape each private listener and forward the samples. Replace the
example targets and backend with yours and mount the token and CA files in the
Collector.

```yaml
receivers:
  prometheus:
    config:
      scrape_configs:
        - job_name: proxcloud-api
          scheme: https
          metrics_path: /metrics
          authorization:
            type: Bearer
            credentials_file: /etc/collector/proxcloud/token
          tls_config:
            ca_file: /etc/collector/proxcloud/ca.pem
          static_configs:
            - targets: ["api-1.example.com:9464", "api-2.example.com:9464"]
exporters:
  otlphttp:
    endpoint: https://telemetry.example.com
    headers:
      Authorization: ${env:OTLP_BACKEND_AUTHORIZATION}
service:
  pipelines:
    metrics:
      receivers: [prometheus]
      exporters: [otlphttp]
```
