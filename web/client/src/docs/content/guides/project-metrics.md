# Project metrics for Prometheus

Your own Prometheus can read the state of the servers, databases, Kubernetes clusters and load balancers in a project. You can then draw charts and send alerts with the tools you already have. This costs nothing: reading metrics adds no charge and uses no quota.

Your operator must have switched project metrics on. If you do not see the level **Metrics** when you create a project access token, ask your operator.

## What you get

| Series | Value | Where it comes from |
|---|---|---|
| `proxcloud_resource_info` | Always 1. The label `name` has the name of the resource. | The project’s resource list |
| `proxcloud_resource_state` | Always 1. The label `state` is `running`, `stopped`, `error` or `other`. | The last known status of the resource |
| `proxcloud_database_disk_used_ratio` | Used part of the disk, from 0 to 1 | The last disk reading of a PostgreSQL, FerretDB or MariaDB database, where the location measures disks |
| `proxcloud_cluster_nodes_desired` | Target number of worker nodes. Absent until the portal knows the target for every group. | Configured sizes for fixed groups and MachineDeployment targets for autoscaled groups |
| `proxcloud_cluster_nodes_ready` | Number of worker nodes that are ready | The node groups of the cluster |
| `proxcloud_server_cpu_usage_ratio` | CPU use of a running server, from 0 to 1 of all its vCPUs | The last reading of the server |
| `proxcloud_server_vcpus` | Number of vCPUs of a running server | The last reading of the server |
| `proxcloud_server_memory_used_bytes` | Memory in use. It can include the cache of the guest system. | The last reading of the server |
| `proxcloud_server_memory_total_bytes` | Memory of a running server | The last reading of the server |
| `proxcloud_server_uptime_seconds` | Time since the server started | The last reading of the server |
| `proxcloud_sample_timestamp_seconds` | Time of a reading, in Unix seconds | The disk reading, with the label `source="database"`, or the server reading, with `source="server"` |
| `proxcloud_truncated` | 1 when the project has more resources than one answer holds, otherwise 0 | The answer itself |

Each resource has the labels `project_id`, `resource_id` and `region`. All but the `proxcloud_server_` series and the time of a reading also have `type`, which is `server`, `database`, `cluster` or `load_balancer`. Only `proxcloud_resource_info` has the name, so a new name does not break the history of the other series.

## Make a token

A token of a service account keeps working when the person who made it leaves. Use one for monitoring.

1. Open **Organization → Members → Service accounts** and select **New service account**. Name it after your monitoring system and keep the level **Read**. If you do not see **Service accounts**, ask an owner of the project.
2. Find the account and select **Tokens → New access token**.
3. Choose the level **Metrics** and an expiry, then select **Create token**.
4. Copy the token. You cannot display it again. The dialog also shows the Prometheus job with the address of your project filled in.

A token of this level reads the metrics of this one project and nothing else. Tokens of the levels **Read**, **Manage** and **Full** can read the metrics too, but give away more if somebody gets hold of them.

## Add the job to Prometheus

Save the token on your Prometheus server as `/etc/prometheus/proxcloud-token`. Let only the user that runs Prometheus read the file. Then add the job from the dialog to `prometheus.yml`. It looks like this:

```yaml
scrape_configs:
  - job_name: proxcloud-project
    scrape_interval: 60s
    scheme: https
    metrics_path: /api/v1/project/<project-id>/metrics
    authorization:
      credentials_file: /etc/prometheus/proxcloud-token
    static_configs:
      - targets: ["api.cloud.example.com"]
```

If the file already has `scrape_configs`, add only the part that starts with `- job_name`. Reload Prometheus afterwards.

For a second project, add a second job with its own name, its own token file and the ID of that project in the path.

## Check that it works

Ask Prometheus for `up{job="proxcloud-project"}`. The value 1 means that the last reading worked. In the console, reload the page: **Last used** beside the token shows a time.

With the value 0, look at the error under **Status → Targets** in Prometheus:

- **401**: the token is wrong, expired or revoked.
- **403**: the service account or the person who made the token may no longer read this project.
- **404**: the project ID is wrong, the token belongs to another project, or your operator has switched project metrics off.
- **429**: the token is used too often. See [Limits](#limits).
- **503**: the portal is busy or cannot read the figures now. Prometheus tries again at the next interval.

Set an alert on `up{job="proxcloud-project"} == 0`. It also tells you when a token has expired.

## Useful queries

A database disk that is more than 80 % full:

```text
proxcloud_database_disk_used_ratio > 0.8
```

A running server using more than 90% of its vCPUs:

```text
proxcloud_server_cpu_usage_ratio > 0.9
```

A cluster with fewer ready workers than its target:

```text
proxcloud_cluster_nodes_ready < proxcloud_cluster_nodes_desired
```

A resource in error:

```text
proxcloud_resource_state{state="error"} == 1
```

Servers that are stopped, with their names:

```text
proxcloud_resource_state{type="server", state="stopped"}
  * on (resource_id) group_left (name) proxcloud_resource_info
```

The last line adds the name to any of these queries.

## Replace a token without a gap

1. Create a second token with the level **Metrics** for the same service account.
2. Write it to a new file in the same folder with the same access rights, then rename that file to `proxcloud-token`. Prometheus never sees a half-written token this way, and reads the file again by itself.
3. Wait for the next reading, reload the console page and check **Last used** beside the new token.
4. Revoke the old token. Match it by its name and hint.

## Limits

- Each token can read the metrics 10 times a minute. An interval of 60 seconds is enough, because the figures do not change faster.
- One answer holds up to 2,000 resources. If a project has more, the rest is missing and `proxcloud_truncated` is 1.
- The portal answers with the last figures it knows. The state, CPU and memory of a server are usually about a minute old and a disk reading about five minutes. The state of a database, cluster or load balancer can be up to about 15 minutes old.
- **A missing series means that the value is not known.** It does not mean zero, and it does not mean that all is well. A resource that is still being created or is being moved is missing too.

## When the project is suspended or deleted

While a project is suspended, its tokens can still read the metrics, but you cannot create new ones. When somebody deletes the project, reading stops at once, and the tokens are removed with the project.

If your operator switches project metrics off, reading stops. You can still see and revoke your tokens with the level **Metrics**.
