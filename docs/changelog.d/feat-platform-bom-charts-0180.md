### Upgrade notes

- **The platform's upgrade from 0.17.x to 0.18.0 replaces no machine and no database, and no customer API server on a site that keeps its number of etcd members.** It replaces the three members of the
  customers' etcd, one at a time, because etcd requests CPU from now on. That takes about one to two minutes (calculated, not measured), and no interruption is expected. The run then writes the new charts on the
  Kubernetes and the Databases provider ([the order](docs/managed-services.md#what-stops-and-for-how-long)).
- **On a platform that keeps one member of etcd (`etcdMembers: 1`) that member restarts**: the API of every customer cluster stops for about 10 to 16
  seconds, and that of some for minutes. Tell the customers first. The plan says so, and refuses the upgrade while a cluster has several control planes.
- **The upgrade is refused while a member of etcd finds no room for its request**, 50m of CPU that no pod of its machine requests. When etcd grows from one member to three
  in the same upgrade all three need it, with 256 MiB of memory each. This can be so where the `kamaji` machines
  autoscale. Add a machine to the group `kamaji` first ([details](docs/managed-services.md#three-members-of-etcd)).
- **Where object storage runs, both stores restart once**, for their place for temporary files. The gateway does not from 0.17.x: its chart 0.4.0 renders what runs already.
- **Press Bump all soon after the platform's upgrade**, at a quiet hour, on the page of the Kubernetes provider. It also brings the clusters
  [the storage driver that formats no disk with data](docs/managed-k8s.md#a-storage-driver-that-can-format-a-disk). It is each cluster's platform update: tell the owners first, and
  look at clusters far behind the pin, where it changes more than the API servers. New clusters request CPU for their API servers
  and the ones that run do not yet. Until they are moved, each new cluster, update or drained `kamaji` machine can take their API away, on test sites for up to 79 seconds
  ([why](docs/managed-k8s.md#cpu-of-a-hosted-control-plane)). The plan and the provider's page say it too.
- **The Cluster API provider for Proxmox restarts once, and from 0.17.0 directly a second provider too**: start when no cluster is being made or gets more nodes
  ([details](docs/managed-services.md#two-controllers-that-restart-once)).
- **A separate sandbox cluster that was built before keeps its chart.** Unless the `kamaji` machines autoscale its API server goes on without a CPU request, and
  **Bump all** does not move it: starting or stopping a sandbox can fail while an API server starts beside it.
- **The container registry stays off until you switch it on.** The plan lists it as `added`, and a platform whose settings do not ask for it gets no pod, volume, address or
  firewall rule of it.
- **A site that upgrades ProxCloud and leaves its platform as it is** keeps every chart, and its new clusters are made as before, with the older storage driver.

### Added

- **The container registry can be switched on** (`spec.registry`) once the platform is on 0.18.0: a private place for the images of each project. A platform run installed it on two
  test sites. Push, pull, a refused push to another project, a quota of 1 GiB and a token that may only pull worked, and the space of a deleted image of 700 MB was back after 47
  minutes. The registry asks the portal for every login, so the platform's machines must reach the portal's API address on port 443, or the run
  ends at the stage `register` ([details](docs/managed-services.md#container-registry)).

### Changed

- **The platform BOM and the installer name build `v0.9.2-pc.4` of the Cluster API provider for Proxmox** (was `-pc.2`), and the clusterctl image `v1.14.4-4` that carries it
  is built from this release's source. A platform gets the build with its upgrade: the provider restarts once and no machine is replaced. On a test site two machines that had hung
  in `Deleting` for five hours were gone 27 seconds after it started, and new nodes took their place. A site of the installer gets it with `make services` or `make install`; `make upgrade` does not run stage 50.
- **The platform BOM names the charts of this release**: `proxmox-kamaji-cluster` 0.3.2 for customer clusters (was 0.2.1), `database-cluster` 0.7.3 (was
  0.6.2), `proxcloud-platform` 0.1.9 (was 0.1.5), `proxcloud-services-gateway` 0.4.0 (was 0.3.3) and, new, `proxcloud-registry` 0.1.0. The platform cluster itself stays on `proxmox-kamaji-cluster` 0.2.1. The upgrade itself moves no existing cluster or
  database to its chart. A platform update does, and for a PostgreSQL or FerretDB database also more instances or backups turned on.
- **The plan of an upgrade names what is left to do**: the line **Kubernetes clusters, afterwards**. The page of the Kubernetes provider counts the clusters that are still
  pinned to a chart before 0.2.2, the first one whose API servers request CPU.
- **Bump all moves no cluster with several API servers while one with a single API server could not be moved before it**, and the console says why a cluster was not moved.

### Fixed

- **The plan says rightly whether API servers are replaced** when etcd grows from one member to three in an upgrade that has begun, and when the platform cluster could not be read.
- **A platform run and the plan read lists of more than 8 MiB from the platform cluster**, such as the pods of all namespaces, page by page and up to 128 MiB. Before, they failed at one.
  Of a list in a customer's cluster the portal still reads 8 MiB at most, and says so when there is more.
- **A refused growth of etcd no longer offers to keep one member** when the store has begun to grow: it does not go back.
