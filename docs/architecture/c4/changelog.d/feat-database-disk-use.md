## 2026-12-25: how full the disk of a managed database is

**What changed:**

- Component "syncjob": the new job `databaseDisks` reads every five minutes how full the volumes of postgresql, ferretdb and
  mariadb databases are, and writes it on their rows in a field of its own, `databaseDisk` (`syncjob/databasedisks.go`, `dbaas/diskuse.go`), which
  no refresh of the list touches. The answers show it as `data.database.disk` while it is young and of the size the row has
  (`cloud/databasedisk.go`).
- New read from the portal to the platform cluster: `stats/summary` of the kubelets of the `dbaas` machines through its API
  server, with the admin credential the runs and the plan use (`platformlife/databasevolumes.go`). On any other
  cluster the provider's Prometheus is asked. No role changes.
- The job reads the log of a PostgreSQL primary that is nearly full, or whose disk nothing measures, for SQLSTATE `53100`.

**Why:** a PostgreSQL whose tables cannot grow goes on running, and CloudNativePG calls it healthy. CloudNativePG reports the size of
no disk, neither on the `Cluster` nor from its instance manager, and SQL cannot tell the free space either. The provider's credential is not
widened: `nodes/proxy` or `pods/proxy` on that cluster reaches every tenant's control plane.

**Diagrams updated:** none (docs/architecture/c4/c3-components.md, row "DBaaS")
