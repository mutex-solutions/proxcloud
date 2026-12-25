### Upgrade notes

- **A site that updates and does nothing sells what it sold: PostgreSQL.** A platform whose MariaDB operator was installed through the API
  gets the engine listed as closed with its next upgrade or apply. No database changes or restarts.
- **If you added `mariadb` to the catalog of a platform's databases provider by hand**, the next upgrade or apply takes it off sale: the tick
  **Sell MariaDB** decides from now on. Customers' MariaDB databases go on, with their backups. To sell it again, upgrade the platform
  first if it is still on release 0.17, which cannot take the tick; then tick the box, save and apply. This concerns only a platform with
  `mariadb` in `spec.databases.engines`.

### Added

- **A managed-services platform sells MariaDB.** Tick **Sell MariaDB** in the settings, save and apply: customers can then create
  MariaDB 11.8 databases with one or three instances. Take the tick away and apply, and no empty one can be created any more; the
  databases that exist go on. It needs a platform release with database chart 0.7.0 or later
  ([details](docs/managed-services.md#database-engines-beyond-postgresql)).
- `spec.databases.offer` names the engines on sale, beside `engines`, which installs their operators. A run keeps the versions and the
  numbers of instances that you set in the provider's catalog.
- **The plan and the Check say when nobody would pay for it**: the plan row `databases.mariadb` and the Check row `database-price`
  warn while no price rule matches a version of MariaDB that customers can create. The row `database-versions` warns when the databases provider
  lists only a version that is out of support, so that nobody could create one.
- The preset `standard` of the API gives the `dbaas` machines 160 GiB disks when the settings sell MariaDB, as the settings page does.

### Changed

- **Saving the databases provider's page leaves alone whether an engine is on sale.** An update through the API that leaves `closed` out of an
  engine's entry keeps what is stored; `"closed": false` puts the engine on sale. On a managed-services platform a save also keeps the
  entry of an engine whose operator an apply installed, today MariaDB, and answers `409` when it would sell MariaDB on a database chart before 0.7.0, as a page opened before an upgrade does.
- **Removing a platform takes MariaDB off sale**: its operator goes with the cluster. The next installation sells it when its settings do.
- The page of a platform's databases provider says what each apply writes over and where the sale of MariaDB is decided.
