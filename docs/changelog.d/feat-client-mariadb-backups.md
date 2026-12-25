### Added

- **The console says how old the last good backup of a MariaDB database is**, in the list of databases, on the database's
  page and under **Backups**: in red when the last run failed, as overdue when a database that is backed up every day has
  none from the last two days, and as not known while the backup store does not answer. The list has the column only in a
  project with a MariaDB database that has backups.
- **Back up, then remove**: before a logical database of a MariaDB database is removed, the console can take a backup, wait
  until it is completed, and remove only then. Closing the window before that removes nothing. Nothing is removed either
  when the databases or users changed in the meantime.
- **The customer reads about how much data a MariaDB backup works for** when creating a database, when enlarging its storage and
  under **Backups**. It is a fifth of `config.database.mariadbStagingGi`, or 4 GiB without that setting. Set it to half of
  the system disk when you run your own database machines with another disk than 40 GiB
  ([details](docs/managed-dbaas.md#provider-registration)). The service list has it as `backupDataGiB`.
- The page of a restored MariaDB database shows which backup it was made from.

### Changed

- **The Backups tab lists up to 100 backups of a MariaDB database**, not 10, and says that the backups are not gone when the store
  does not answer.
- **Deleting a MariaDB database says that its backups cannot be restored from the console afterwards.** The text promised that they
  are kept until their retention expires.
