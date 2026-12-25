### Upgrade notes

- **Deleting a MariaDB database now deletes its volumes**, also while the project has other databases. They stayed for good.
  The provider's credential needs `get` and `delete` on volume claims for it, as for the rebuild of an instance: a
  managed-services platform gets them with `proxcloud-platform` 0.1.6 or later, once the platform BOM names it, a database
  cluster you run yourself with `deploy/dbaas-cluster/rbac.yaml`. Until then the volumes stay, and with them the database's
  secrets and the project's namespace. The API's log says so, and each sweep tries again.
- **Volumes of MariaDB databases that were deleted before this version stay** while the project has a database. The guide has the
  [commands that list them](docs/managed-dbaas.md#the-volumes-of-a-deleted-mariadb-database).
- **A MariaDB copy that was restored from the console or through the API before this version and never started is not repaired by the upgrade.** Leave copies
  that run alone. Restore again and look at the new copy before you delete a failed one, because its volumes now go with it. If the
  source or the backup is gone, keep the failed copy
  ([details](docs/managed-dbaas.md#what-a-mariadb-restore-needs-of-its-source)).
- **MariaDB databases from before this version**: a backup goes into several instances only when the syncs that ArgoCD remembers before and
  after it both had several. One from between a sync with three instances and a later one with a single instance goes into one
  ([details](docs/managed-dbaas.md#what-a-mariadb-restore-needs-of-its-source)).
- A site that does nothing keeps its databases, passwords, secrets and volumes. No database restarts, no chart is published, and no
  new right is needed. The other engines change only where a line below names them or every engine.

### Changed

- **A MariaDB database whose Application was lost or removed by hand keeps its volumes, its secrets and the project's namespace.**
  Its secrets were deleted, and with the project's last database the volumes too. The API's log names such a database, and the guide says
  how to let it go ([details](docs/managed-dbaas.md#the-volumes-of-a-deleted-mariadb-database)).
- **A restore from a database that was deleted says so**, for every engine. The answer named the version and the location.

### Fixed

- **A restored MariaDB database starts.** Its data has the `root` password of its source and the operator expected another one,
  so it restarted for ever and was billed. The portal now copies the password before it creates anything, and refuses the restore when it
  is not there. A source that was just deleted works until its password is removed, some minutes later
  ([details](docs/managed-dbaas.md#what-a-mariadb-restore-needs-of-its-source)).
- **The delete of a MariaDB database with several instances ends.** ArgoCD waited for ever for a ClusterRoleBinding that the operator makes
  and Kubernetes never collects, so the volumes stayed and the project could not be removed
  ([details](docs/managed-dbaas.md#the-volumes-of-a-deleted-mariadb-database)).
- **A backup of a MariaDB database with one instance is refused for a new database with three.** It got the rows and never
  became ready. The list of backups says so for each file (`restoreMaxReplicas`), the database's row for the newest one
  (`restore_max_replicas`). From three instances into three or into one it works.
- **The password of a database user whose name ends in `_marker` stays**, for every engine with users. The periodic clean-up took its secret for the leftover of a
  deleted database and removed it.
- **A new password of a MariaDB database works within about a minute**, for `app` and for a customer's own users. It took up to 11
  hours, and the old one worked until then. Existing databases get it with their next reset.
