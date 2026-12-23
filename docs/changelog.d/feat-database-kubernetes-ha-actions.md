### Upgrade notes

- **Changing the version or the parameters of a database right after another change can answer `409`.** `UPGRADE` and
  `SET_PARAMETERS` wait until the earlier change is on the cluster. A script that sends several changes in a row waits
  and sends the refused one again. While it waits, `SET_PARAMETERS` only takes back the parameters applied last.
- **The price preview (`POST /pricing/{projectId}/service/{serviceId}` and `/types`) can answer an error.** It is `500`
  when a price plan cannot be read, and `422` when a rule cannot rate the resource. Both answered `200` with an empty
  list or a price that was too low before.
- **A MariaDB database with several instances on a chart before 0.6.2 can no longer be restarted, resized, upgraded or
  given other parameters.** This holds for taking parameters back too. Move it to `database-cluster` 0.6.2 first, and
  wait until that sync succeeded ([why](docs/managed-dbaas.md#actions-a-database-does-not-take-now)).
- **Upgrade the platform soon after the portal.** Until a platform run has recorded how many members the shared etcd has,
  a customer can give a cluster three control plane replicas, with a warning. There is no way back, and it does not
  protect the cluster while etcd has one member.

### Added

- **High availability for an existing Kubernetes cluster.** `SET_HA` gives the control plane three replicas instead of
  one, also from the cluster's page and with the MCP tool `enable_kubernetes_ha`. The console shows the price before and
  after, and sends nothing before it could read it. The two more are billed once they exist, and the page shows "1 of 3
  replicas" until then. It cannot be turned off again. The API can fail requests for some seconds while it is applied. See
  [High availability of the control plane](docs/managed-k8s.md#high-availability-of-the-control-plane). Not run on a lab yet.
- **`kubernetesHA` in a project's service list** says whether a location offers it, and why not.
- **Several instances of a database on a small site.** The database provider takes
  `config.database.scheduling.antiAffinity` (`required` or `preferred`) and `machines`. With `preferred` and database
  chart 0.6.2, three instances run on fewer than three machines
  ([table](docs/managed-dbaas.md#several-instances-on-a-small-site)). The console says there that instances on one node
  stop together (`databasePlacementNote`). On an older chart a new database gets no more instances than there are
  machines (`databaseMaxNewReplicas`); an existing one may be scaled when its own chart is 0.6.2 or later.

### Changed

- **`SCALE_REPLICAS` writes the location's current placement when it adds instances.** Before, a database made with one
  instance kept the placement of its create. A setting that was removed from the provider goes too. It answers `409` when
  the database's own chart is older than 0.6.2 and the location has fewer database machines than the instances asked for:
  the new ones would have stayed Pending.
- **A Kubernetes cluster with high availability is refused at create** (`409`) where the platform is known to run its
  shared etcd with fewer than three members: the API would still stop with one machine.

### Fixed

- **A price that could not be read is no longer shown as "no price" or as a lower one.** The price preview now answers an
  error.
- **A failed read of the organization no longer lets a suspended project start sandboxes.** The request answers an error.
- **A new database version and new parameters no longer block each other.** Sent one shortly after the other, both
  reached CloudNativePG in one change. With several instances from database chart 0.6.2 on it refuses that.
- **A replicated MariaDB no longer loses writes to a restart from the console or by autoscaling.** On charts before
  0.6.2 the application could write on the old primary while the operator moved it.
