### Upgrade notes

- **The platform upgrade makes room for three etcd members first.** It needs 32 GiB on the boot store of each Proxmox node of
  the `kamaji` group, and memory in that group for its control planes, the largest one twice, and 768 MiB. The plan shows the
  row `etcd.members` and refuses the upgrade while there is no room.
- **The Homelab preset has room for two tenant clusters with one control plane.** Its one `kamaji` machine of 4 GiB is too small for
  the growth with three of them, or with one that has three control planes. Give the group more or larger machines with an apply
  before the upgrade.
- **A site without the room can keep one member** (`spec.clusters[0].etcdMembers: 1`,
  [how](docs/managed-services.md#three-members-of-etcd)), as long as no tenant cluster has several control planes. There the API
  of every tenant cluster still stops while etcd restarts: tell the tenants first. New clusters with three control planes
  are refused there from the moment the run is about to restart etcd.
- **The API servers of every tenant cluster are replaced once**, one cluster at a time. Requests keep being answered. A
  connection that stays open, such as a watch or `kubectl logs -f`, is closed once and must be made again. A request sent on
  it in that moment can be refused or get a `503` with `Retry-After`: `kubectl` and clients built with client-go send most of these
  again by themselves ([which not](docs/managed-services.md#three-members-of-etcd)).
- **The konnectivity agents of every tenant cluster are replaced once more**, one machine at a time. In a cluster with one machine
  webhooks, `kubectl logs` and `exec` fail for the seconds that takes.
- **When the run stops, press Retry soon.** Tenant clusters that wait for their turn serve as before and cannot be changed
  or deleted until then. The run's message names them all, and apart from them the one it was at. When the new API servers of that
  one do not start because of a setting, have it corrected first: the Retry takes the new one.
- **Do not start a portal of 0.16 on an upgraded platform.** Its apply stops at etcd, where nobody can take
  members away any more, but only after it has put Cilium and CloudNativePG back, and every tenant database restarts for that.
- Tried on a test cluster, not on a lab. A services cluster built by the installer is not changed by this.

### Added

- **etcd of the tenant clusters has three members.** One restart of the only member stopped the API of all tenant clusters,
  those with three control planes too. An upgrade now grows the store from one member to three and then replaces the
  members one at a time. New platforms start with three. The run saves and checks a snapshot first
  ([details](docs/managed-services.md#three-members-of-etcd)).
- `status.etcd` of an installation: the members, their ids, the snapshot, the end of the certificates and the tenant clusters a
  run has paused.
- A warning in the plan when the disk of etcd is slow.

### Changed

- **Tenant API servers leave the load balancer before they stop**, so no new connection reaches one that is stopping, and the new
  ones get requests only when they can reach the cluster's webhooks and aggregated APIs. The run waits up to 5 minutes for that
  ([limits](docs/managed-services.md#three-members-of-etcd)). The requests for memory of an autoscaling `kamaji` group take
  the same way.
- **The konnectivity agents of a tenant cluster look for new API servers all the time** (`--sync-forever`), from the first time a
  run replaces its API servers. It costs about 2% of a
  CPU core for each machine of a cluster, half of it at its API servers.
- **The run stops when the parts of the store contradict each other**, before it writes to it: a member that etcd does not list, a
  volume that is gone or a StatefulSet that was scaled down, against the addresses the tenant API servers were given.
- A Cancel waits while etcd stands between two voting members and three, and while the API servers of a tenant cluster are being
  replaced. Both take a minute or two; when the new API servers of that cluster cannot start, up to the end of the stage's time.

### Fixed

- **The certificates of the tenants' etcd no longer end after one year.** The chart signed them for a year and never again:
  every tenant API would have stopped then. Each apply now issues them again from the same CA, until the CA's own end
  (`status.etcd.certsEnd`). New platforms and those with one member get this too.
