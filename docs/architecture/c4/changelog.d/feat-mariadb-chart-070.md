## 2026-12-25: a MariaDB replica is made again from the backup store

**What changed**
- Chart `database-cluster` 0.7.0: for a MariaDB with several instances and backups, mariadb-operator repairs a replica that
  cannot follow the primary. It takes a backup of another instance into the project's bucket, empties the replica's volume and
  restores that backup there. Until now nothing repaired it.
- The jobs of a backup, a restore and such a repair have a limit on the system disk of the database machine
  (`mariadb.stagingGi`, from `config.database.mariadbStagingGi`), and the scheduler lets one run after the other.
- The template for that backup is in the sync wave of the MariaDB (0), because a MariaDB with a broken replica is not ready
  before the operator has it, and ArgoCD would wait for that.
- The portal moves a MariaDB with several instances to 0.7.0 only from a fully applied 0.6.2 to 0.6.4: the new chart restarts it.
  All instances must be ready, which it reads from the `MariaDB` object, also before backups are turned on there.
- From the same object it reads the error of a replica and whether its repair has begun. In between it refuses every change that
  restarts the database or grows its volumes (`holdForRepair` in `PatchDatabaseApp`, the one place all of them go through).

**Why**
- The primary's logs now expire where there are backups, so a replica that was away for long would never come back by itself.
- A copy without a limit could fill the machine's disk and evict other customers' databases.

**Diagrams updated:** none; `c3-components.md` (row "DBaaS")
