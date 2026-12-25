### Upgrade notes

- **The disk of a managed database is measured every five minutes** (See #1338). A managed-services platform needs nothing for it: no
  platform upgrade, no new right, and no database restarts. The portal asks the kubelets of the `dbaas` machines with the credential
  it runs the platform with. On a database cluster you run yourself it uses the provider's Prometheus, as disk
  autoscale does. A site without one keeps working as before and shows the use as not known.

### Added

- **A database whose disk is almost full says so, before writes fail** (See #1338). From 85 % on, the page of a PostgreSQL, FerretDB or MariaDB
  database warns with **Grow storage** beside it, and shows the use of each instance. The operator sees both under
  **Cloud resources**. In the API it is `database.disk` on the row ([details](docs/managed-dbaas.md#how-full-the-disk-is)).

### Fixed

- **A PostgreSQL that is `READY` while its writes fail for lack of room says that the disk is full** (See #1338). Until now the page
  said it only when the database had stopped. Where nothing measures the disk, the database's log tells it.
