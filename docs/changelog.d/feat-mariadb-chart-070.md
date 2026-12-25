### Upgrade notes

- **A site that updates and does nothing keeps every database as it is.** An existing MariaDB database keeps its chart, and no
  other engine changes with the new one. This change publishes no chart, and the platform BOM keeps `database-cluster` 0.6.2 until
  the new one is published. Until then the consoles do not sell MariaDB.
- **Moving a MariaDB database to `database-cluster` 0.7.0 restarts it** (`bump-chart`). One instance is away while it starts;
  with several the replicas restart first and the primary last. Its proxies are replaced, which closes open connections,
  and one with backups takes one full backup. Move them one by one
  ([details](docs/managed-dbaas.md#a-mariadb-database-from-chart-070)).
- **A database with several instances needs one of the charts 0.6.2 to 0.6.4 first, and all its instances ready.** Otherwise
  `bump-chart` to 0.7.0 answers `409`, or lists the database under `errors`: the restart could lose writes, or never end
  ([how to go](docs/managed-dbaas.md#actions-a-database-does-not-take-now)).
- **Look at the system disks of the database machines before you move a database**, also on a managed-services platform. From
  0.7.0 on a backup or a restore of MariaDB asks for 20 GiB of a machine's disk, whatever size the disk has, and waits when no
  machine has them free. Nothing sets another figure for you: put half of the disk into `config.database.mariadbStagingGi` when
  it is not 40 GiB, for example 80 for 160 GiB. With disks of about 22 GiB or less no backup starts before you do.
- **From 0.7.0 on only about 4 GiB of data can be backed up with that default**, on any disk, when it does not compress, and
  about 16 GiB with the figure 80. These are estimates from a run without other writes. A backup that needs more is stopped and
  shows as failed, also where it passed before; one that is over the limit for a short time can still pass.

### Added

- **Database chart `database-cluster` 0.7.0 makes MariaDB ready to be sold.** Every other engine renders what 0.6.4 did.
  - A replica that can no longer follow the primary is made again from a backup, in a database with several instances and backups.
    Turning backups on later brings this too, and restarts the instances one after the other.
  - The copy that a backup or a restore makes on a machine's system disk has a limit, and with half of the disk as the limit the
    jobs run one after the other there. Before, a large one could fill the disk. A backup may take 12 hours; before, it was stopped after one.
  - The memory is used: half of it is the buffer pool, unless you set another size. It was 128 MiB at every size.

### Changed

- MariaDB runs 11.8.10 and 11.4.14 on 0.7.0, pinned by digest, as is its proxy.
- **On 0.7.0 a MariaDB database whose replica has an error refuses a restart, a resize, new parameters, a larger disk and another
  chart with `409` until the repair of that replica has begun**, about five minutes after the error. Such a change would stop the
  repair for good ([details](docs/managed-dbaas.md#actions-a-database-does-not-take-now)).
- A larger disk restarts the instances of a MariaDB database with several instances and backups on 0.7.0, because the limit of
  the logs follows the size of the disk.
- A MariaDB database goes back to the default of 20 GiB for the copy of its backups when `config.database.mariadbStagingGi` is
  taken off the provider, with the next change of its backups or its chart. It kept the old figure.

### Fixed

- **A MariaDB database takes as many connections as `max_connections` says** (chart 0.7.0). `app` had 20 at most, a customer's
  own user 10, and the proxy stopped at 1,024.
- **Binary logs of a MariaDB database with several instances and backups are cut** (chart 0.7.0). They go after three days, and
  on 11.4 and 11.8 also when they take more than a fifth of the disk. Before, they stayed until the disk was full. They still
  stay while no replica is connected, and in a database without backups, where a replica that was away needs them.
- **A MariaDB database that moves to a newer series gets its system tables upgraded** (chart 0.7.0).
