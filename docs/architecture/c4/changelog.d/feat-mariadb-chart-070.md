## 2026-12-25: a MariaDB replica is made again from the backup store

**What changed**
- Chart `database-cluster` 0.7.0: for a MariaDB with several instances and backups, mariadb-operator repairs a replica that
  cannot follow the primary. It takes a backup of another instance into the project's bucket, empties the replica's volume and
  restores that backup there. Until now nothing repaired it.
- The jobs of a backup, a restore and such a repair have a limit on the system disk of the database machine
  (`mariadb.stagingGi`, from `config.database.mariadbStagingGi`), and the scheduler lets one run after the other.
- The job of a restore asks for the CPU and memory of the new database, because its volume stays on the machine where that job runs.
- A platform run writes `config.database.mariadbStagingGi`, half of the disk of the `dbaas` machines, to the databases provider of
  a platform that runs MariaDB, and `mariadbStagingGiByRun` beside it, by which the next run knows its own figure from one set by hand
  (`adoptStaging` in `internal/platformlife/databases.go`). The run locks the row it adopts and reads it again (`PlatformRegister`), and a
  save of the provider keeps what the row has then unless it is about the figure (`keepStaging`), so neither takes back what the other wrote.
- The template for that backup is in the sync wave of the MariaDB (0), because a MariaDB with a broken replica is not ready
  before the operator has it, and ArgoCD would wait for that.
- The portal moves a MariaDB with several instances to 0.7.0 only from a fully applied 0.6.2 to 0.6.4: the new chart restarts it.
  All instances must be ready and without a replication error, which it reads from the `MariaDB` object, also before backups are turned on there.
- From the same object it reads the errors of the replicas, how old they are, and whether a repair has begun. In between it refuses every change that
  restarts the database or grows its volumes (`holdForRepair` in `PatchDatabaseApp`, the one place all of them go through).

**Why**
- The primary's logs now expire where there are backups, so a replica that was away for long would never come back by itself.
- The scheduler took a machine for the volume by a job that asked for nothing, and the database then had no room there.
- A copy without a limit could fill the machine's disk and evict other customers' databases.

**Diagrams updated:** none; `c3-components.md` (row "DBaaS")
