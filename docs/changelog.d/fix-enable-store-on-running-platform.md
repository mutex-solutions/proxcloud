### Fixed

- **Object storage can be enabled on a platform that already runs** (`internal/platformlife/objectstore_run.go`). In
  `v0.16.0` the apply stopped in stage `workload-platform` with `object_store_preserved`, "The workload already holds
  claims or volumes under the store namespaces": the check counted every volume of the platform cluster, and Kamaji's
  etcd always has one. Only an installation that had object storage in its first apply got through. The check now looks
  at the volumes of the two store namespaces, and at volumes without an owner, which a fresh claim could bind. A site
  that met the refusal applies again after the upgrade; nothing has to be cleaned up.
