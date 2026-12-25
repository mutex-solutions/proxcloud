### Upgrade notes

- A site that updates and does nothing keeps its databases, schedules and backups as they are; nothing restarts, and no chart, setting or right is
  new. **Restore** can be pressed in the console again for MariaDB databases with backups, also where MariaDB is off sale: so
  customers can still make a new MariaDB database there, from a backup.

### Added

- **Customers restore a MariaDB backup from the console**, next to the backup or in the form for a new database. They choose
  the file, and the form offers only as many instances as that file can start: a backup of one instance starts one. The form also says that
  the source's other database users come along with their old passwords, and that later changes are not in it
  ([details](docs/managed-dbaas.md#what-a-mariadb-restore-needs-of-its-source)). There is no copy from one instance to three: that needs an
  empty database and a dump.
- **The console says how old the last good backup of a MariaDB database is**, in the list of databases, on the database's
  page and under **Backups**: in red when the last run failed, as overdue when a database that is backed up every day has
  none from the last two days, and as not known while the backup store does not answer. The list has the column only in a
  project with a MariaDB database that has backups.
- **Back up, then remove**: before a logical database of a MariaDB database is removed, the console can take a backup, wait
  until it is completed, and remove only then. Closing the window before that removes nothing. Nothing is removed either
  when the databases or users changed in the meantime, or when the new backup could not be restored at this location.
- **`MANAGE_ACCESS` takes `expected`**, the databases and users as you read them, for every engine with users. If somebody changed them since, it
  answers `409` and changes nothing ([details](docs/api.md#route-groups)). `CREATE_BACKUP` of a database answers `requestedAt`, and a MariaDB backup in
  `LIST_BACKUPS` has `restorable: false` when no create at its location takes it.
- **The customer reads about how much data a MariaDB backup works for** when creating a database, when enlarging its storage and
  under **Backups**. It is a fifth of `config.database.mariadbStagingGi`, or 4 GiB without that setting. Set it to half of
  the system disk when you run your own database machines with another disk than 40 GiB
  ([details](docs/managed-dbaas.md#provider-registration)). The service list has it as `backupDataGiB`.
- The page of a restored MariaDB database shows which backup it was made from.

### Changed

- **Databases & users does not overwrite what somebody else changed meanwhile**, for every engine. A database that another window had added
  was dropped with its data by the next change. Now that change is refused.
- **The Backups tab lists up to 100 backups of a MariaDB database**, not 10, and says that the backups are not gone when the store
  does not answer.
- **Deleting a MariaDB database says that its backups cannot be restored from the console afterwards**, and to restore one first. The
  text promised that they are kept until their retention expires.

### Fixed

- **A database can be removed under Databases & users while a user still has a grant on it.** The console kept the grant in the request, and the
  API refused it.
