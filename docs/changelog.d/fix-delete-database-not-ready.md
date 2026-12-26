### Upgrade notes

- **The provider's credential needs a new right to end the delete of a database that is not ready**: `delete` on
  `clusters.postgresql.cnpg.io` and `mariadbs.k8s.mariadb.com`. A managed-services platform gets it with `proxcloud-platform` 0.1.9, in
  its upgrade to this release. On a database cluster you run yourself, apply `deploy/dbaas-cluster/rbac.yaml` again. Until then a delete works as
  before, and the API's log has one line for each try that says what to update.
- **A database that was deleted before the update and still runs is not cleaned up by itself.** Look for it on every site that sold
  PostgreSQL or MariaDB: it keeps memory and volumes, and no console shows it. The guide has the commands to
  [find such a database and end it](docs/managed-dbaas.md#a-deleted-database-that-goes-on-running), and says what that does to its backups.
- A site that does nothing keeps its databases as they are: nothing restarts, and only a delete that was asked for does anything new.
  Backups, their retention and the restore of a deleted MariaDB database are as before.

### Fixed

- **The delete of a database that is not ready ends**, for PostgreSQL and MariaDB. When its machine was lost, its disk or its machine was
  full or its replicas were being repaired, the delete could wait for ever, while the instances went on running and kept their
  memory and volumes. The portal now deletes the operator's object itself, right after the Application, and the periodic clean-up
  does it again while the Application is still there ([details](docs/managed-dbaas.md#a-deleted-database-that-goes-on-running)).
  A pod on a lost machine goes when the machine is back or its `Node` object is deleted; until then the project's namespace stays, so
  the project takes new databases.
- **The delete of a healthy PostgreSQL database ends while clients are connected.** With a logical database added under **Databases & users**,
  one open connection to it was enough to hold the whole delete.
