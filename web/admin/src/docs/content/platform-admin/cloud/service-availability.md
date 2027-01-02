# Turning Services On and Off

## Stop new orders

Open **System > Cloud providers**, choose the provider and select **New resources**. Turn off a product and confirm. The change takes effect immediately. Turn it back on to accept new orders again. You need **Manage external services**.

Customers can still see and manage what they have. The console, API, MCP and E2B reject new orders on this provider with `403` and name the product, for example `Servers are not offered at this location.` The setting does not change sync, metering or billing.

| Turn off | What still works |
|---|---|
| Servers | Existing server actions, images, networks and volumes. Cluster workers can still start. |
| Servers from disk files | Imports already in progress and ordinary server creates. |
| Volumes or load balancers | Existing resources and requests from running Kubernetes clusters. |
| Kubernetes clusters | Worker replacement, node group changes, autoscaling and upgrades. |
| GPU node groups | Existing groups can shrink, upgrade and scale within their maximum. New GPU groups and increases to the node count or maximum are refused. |
| Databases | Backups, resize and restores, even though a restore creates a database. |
| Buckets, file shares or DNS zones | Existing data, access keys, settings and records. |
| Sandboxes | Running sandboxes and functions. |
| Functions | Calls, deployments, wake and scaling. Leave the function runtime on. |
| Registry tokens for new customers | Projects with images or a current or revoked customer token on the registry can still get tokens. Pushes, pulls and build logins continue. |

Each provider keeps its choices through a managed services update. The upgrade does not change any existing switch or enable imports of customer disks.

**Servers from disk files** is off by default. Set up an import store and [the Linux repair CD](migration.md) on the ISO store before turning it on. Leave **Servers** and compute sync on. Customers then see **From a disk file** on Create server. The repair CD alone does not open this option.

## HTTP routing and cookie sessions

This separate Proxmox offer is off by default. Use **New resources > HTTP routing and cookie sessions** on the compute provider after upgrading all API, job, sync and apply processes and consoles. Verify API level 12 or later on every replica and publish the current Debian 13 or Ubuntu 26.04 appliance image on every placement node. Replace incompatible pairs and migrate incompatible singles to new load balancers before enabling the offer. See the [load-balancer operator prerequisites and rollback steps](https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#enable-http-routing-for-tenant-load-balancers).

Closing does not change live traffic or stop ordinary load balancer orders. Customers can remove individual rules without changing the remaining rules or their order, and can remove cookie sessions. New rules, edits, reordering and new or changed cookie sessions are refused. Public HTTP routing is not access control. For managed Kubernetes, use [Gateway API HTTPRoutes](https://github.com/mutex-solutions/proxcloud/blob/main/docs/managed-k8s-gateway-api.md#several-hosts-and-paths-on-one-public-port); this switch does not affect cluster load balancers.

To roll back, close the offer, pause unrelated edits and move traffic or make the default pools safe. Remove rules and cookie sessions on the new version and verify that both appliances of each pair and every single have applied the reduced configuration. Never go back with active HTTP policy. An older version starts only on the dump of the portal database from before the upgrade: see [Going back from 0.20.0](https://github.com/mutex-solutions/proxcloud/blob/main/deploy/charts/proxcloud/README.md#going-back-from-0200).

## Disable a provider

To refuse every new order on a provider at once, open its **Configuration** tab, set **Status** to **Disabled** and save. Customers get `503` with `This location takes no new work now.`

| Refused | What still works |
|---|---|
| New servers, volumes, networks, security groups, images, load balancers, clusters, databases, buckets, shares, DNS zones and sandboxes | Everything that runs. Customers can still see, stop and delete it. |
| Restores and clones into a new server or database, and server imports | Work that was accepted before you disabled the provider. |
| Snapshots, backups on request and public IPs | Deleting a snapshot, detaching a volume or a public IP. |
| New S3 keys and changes that raise or remove a bucket's byte or object count limit | Listing, rotating and deleting existing keys, and setting or lowering limits. |
| Larger servers, volumes and databases, more replicas, more or larger cluster nodes | Changes to a smaller size. Running clusters still replace nodes and scale within their maximum. |

Running functions are the exception: they [stop when the sandbox provider is disabled](sandboxes.md).

ProxCloud does not read a disabled provider for usage. What is charged meanwhile goes by the last known state. To stop orders and keep metering, use **New resources** instead.

Set **Status** back to **Public** or **Private** to accept orders again. The change takes effect immediately.

## Sync and metering

**Do not use this tab to stop orders.** This is the former **Services** tab. Turning off `compute` here stops the entire Proxmox sync and the meter. After 30 minutes without a verified sample, servers stop accruing charges even if they are running. This gap is not billed later.

These switches control the client menu and what ProxCloud reads. They are not a general way to stop orders. Changes take effect when you press **Save sync settings**.

**DNS is an exception.** Turning off `dns` here also blocks creating PowerDNS zones and connecting hosted zones. To reopen orders, enable `dns` for the provider's region, save the sync settings and turn on **DNS zones** under **New resources**.

Keep `database` on here to allow restores. To stop only new database orders, use **New resources**.

The toggles live in the provider document under `config.services[<slug>][<region>]`. A provider with no `services` map at all counts as having every service on.

![The former Services tab with per-region switches](/docs-img/enable-disable-services-tab.png)

*Before the update, with example data. These switches are now under Sync and metering.*

### Menu and sync switches

| Provider kind | Service slug | What clients get in the portal |
|---|---|---|
| `proxmox` | `compute` | Servers and key pairs |
| `proxmox` | `image` | Images (OS templates and project templates) |
| `proxmox` | `volumev3` | Volumes and snapshots |
| `proxmox` | `network` | Private networks and security groups |
| `ceph-s3`, `rustfs` | `object-store` | Object storage buckets and S3 access keys |
| `truenas` | `shares` | NFS and SMB file shares |
| `powerdns` | `dns` | DNS zones |
| `dns-hosted` | `dns` | DNS zones that stay at Cloudflare |
| `kamaji` | `kubernetes` | Managed Kubernetes clusters |
| `dbaas` | `database` | Managed database clusters |
| `sandbox` | `sandbox` | Sandboxes and their E2B API keys |
| `registry` | `registry` | The container registry: private images and access tokens. The switch only hides the page. The registry and its tokens go on working |

A new Proxmox provider starts with `compute`, `network`, `volumev3` and `image` enabled in its region. Each of the other kinds starts with its single service enabled.

### Menu visibility

- **Per region.** Enabling a service in one region makes it available only to clients in that region.
- **Hiding a service everywhere.** A service stays visible in the portal as long as it's enabled in *any* region of *any* provider. To take a managed service (Kubernetes, Databases, Object storage, Container registry) away from all clients without touching the providers, turn it off under **System > Platform > Managed services shown to tenants**. That only hides it in the portal: the providers keep syncing, and existing resources keep running and billing.

### When you stop reading a service

- The matching section disappears from the client portal navigation for the affected regions.
- The periodic sync honours the toggle:
  - On a Proxmox provider, turning off `compute` stops the sync of all its resources: servers, volumes, templates, networks and security groups. The other three Proxmox toggles only change what the portal shows.
  - Turning off `object-store`, `kubernetes` or `database` stops the sync of buckets, Kubernetes clusters or database clusters. An object store is read as long as `object-store` is on in one of its regions. Switched off, its buckets keep the last size that was read, and are billed by it. The same holds for a store installed from **Managed services** while its provider is disabled, except on a site whose region key is `us-east-1`: that store is still read, as every other object store of a disabled provider is.
- Stopping sync does not delete any resource.
