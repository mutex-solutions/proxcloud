### Upgrade notes

- **The platform's upgrade from 0.17.x to 0.18.0 replaces no machine and no database, and no customer API server on a site that keeps its number of etcd members.** It replaces the three members of the
  customers' etcd, one at a time, because etcd requests CPU from now on. No interruption is expected. The run then writes the new charts on the
  Kubernetes and the Databases provider ([the order](docs/managed-services.md#what-stops-and-for-how-long)).
- **On a platform that keeps one member of etcd (`etcdMembers: 1`) that member restarts**: the API of every customer cluster stops for about 10 to 16
  seconds, and that of some for minutes. Tell the customers first. The plan says so, and refuses the upgrade while a cluster has several control planes.
- **The upgrade is refused while a member of etcd finds no room for its request**, 50m of CPU that no pod of its machine requests. This can be so where the `kamaji` machines
  autoscale. Add a machine to the group `kamaji` first ([details](docs/managed-services.md#three-members-of-etcd)).
- **Press Bump all soon after the platform's upgrade**, at a quiet hour, on the page of the Kubernetes provider. It is each cluster's platform update: tell the owners first, and
  look at clusters far behind the pin, where it changes more than the API servers. New clusters request CPU for their API servers
  and the ones that run do not yet. Until they are moved, each new cluster, update or drained `kamaji` machine can take their API away for up to a minute
  ([why](docs/managed-k8s.md#cpu-of-a-hosted-control-plane)). The plan and the provider's page say it too.
- **From 0.17.0 directly**, two Cluster API providers also restart once, as in the upgrade to 0.17.1: start when no cluster is being made or gets more nodes
  ([details](docs/managed-services.md#two-controllers-that-restart-once)).
- **A separate sandbox cluster that was built before keeps its chart.** Unless the `kamaji` machines autoscale its API server goes on without a CPU request, and
  **Bump all** does not move it: starting or stopping a sandbox can fail while an API server starts beside it.
- **A site that upgrades ProxCloud and leaves its platform as it is** keeps every chart, and its new clusters are made as before.

### Changed

- **The platform BOM names the charts of this release**: `proxmox-kamaji-cluster` 0.3.1 for customer clusters (was 0.2.1), `database-cluster` 0.6.4 (was
  0.6.2) and `proxcloud-platform` 0.1.7 (was 0.1.5). The platform cluster itself stays on `proxmox-kamaji-cluster` 0.2.1. The upgrade itself moves no existing cluster or
  database to its chart. A platform update does, and for a PostgreSQL or FerretDB database also more instances or backups turned on.
- **The plan of an upgrade names what is left to do**: the line **Kubernetes clusters, afterwards**. The page of the Kubernetes provider counts the clusters that are still
  pinned to a chart before 0.2.2, the first one whose API servers request CPU.
- **Bump all moves no cluster with several API servers while one with a single API server could not be moved before it**, and the console says why a cluster was not moved.

### Fixed

- **The plan says rightly whether API servers are replaced** when etcd grows from one member to three in an upgrade that has begun, and when the platform cluster could not be read.
