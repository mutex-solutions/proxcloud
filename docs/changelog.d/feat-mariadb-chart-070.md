### Upgrade notes

- **Before you move a MariaDB database with several instances to the new chart, compare its instances** if the machine of its primary ever
  stopped hard, by a power cut or a forced stop. On the charts before, replicas could miss writes after that without an error, and the
  update makes one of them the primary ([how](docs/managed-dbaas.md#a-mariadb-whose-replicas-lack-rows)). A managed-services platform has not sold MariaDB
  before this release.
- **A site that updates and does nothing keeps every database as it is.** An existing MariaDB database keeps its chart, and no
  other engine changes with the new one. The consoles sell MariaDB only where the release's own database chart is 0.7.0 or later.
- **Moving a MariaDB database to `database-cluster` 0.7.0 restarts it** (`bump-chart`). One instance is away while it starts;
  with several the replicas restart first and the primary last. Its proxies are replaced, which closes open connections,
  and one with backups takes one full backup. Move them one by one
  ([details](docs/managed-dbaas.md#a-mariadb-database-from-chart-070)).
- **A database with several instances needs one of the charts 0.6.2 to 0.6.4 first, and all its instances ready and without a replication error.** Otherwise
  `bump-chart` to 0.7.0 answers `409`, or lists the database under `errors`: the restart could lose writes, or never end
  ([how to go](docs/managed-dbaas.md#actions-a-database-does-not-take-now)).
- **On a database cluster you run yourself, look at the system disks of the database machines before you move a database.** From
  0.7.0 on a backup or a restore of MariaDB asks for `config.database.mariadbStagingGi` of a machine's disk, or for 20 GiB where the
  provider has no such key, whatever size the disk has, and waits when no machine has them free. Put half of the disk there when
  it is not 40 GiB, for example 80 for 160 GiB. Send the whole `config.database` block back with this one key changed
  ([the command](docs/managed-dbaas.md#one-key-of-the-database-block)): an update replaces the block, and a body with this key
  alone deletes the engines on offer and the backup store. With disks of about 22 GiB or less no backup starts before you do. On a
  managed-services platform that runs MariaDB the next apply or upgrade writes that half; a figure you set by hand stays, and an update
  without an apply writes nothing ([details](docs/managed-dbaas.md#provider-registration)). The databases that exist take a new
  figure [when you ask for it](docs/managed-dbaas.md#a-new-figure-for-the-databases-that-exist).
- **From 0.7.0 on a backup has a largest size**: about a tenth of the disk of data that does not compress when the figure is half of it, 4 GiB
  with 40 GiB and 16 GiB with 160 GiB. These are estimates from a run without other writes. A backup that needs more is stopped and
  shows as failed, also where it passed before; one that is over the limit for a short time can still pass.
- **A MariaDB database can stay read-only when its primary goes away while a replica has an error or is being repaired**, on every
  chart. This is a limit of mariadb-operator 26.10.2. The guide says how the platform's operator gets it going again
  ([what to do](docs/managed-dbaas.md#a-primary-that-goes-away-while-a-replica-is-broken)).

### Added

- **Database chart `database-cluster` 0.7.0 makes MariaDB ready to be sold.** Every other engine renders what 0.6.4 did. The release has it as
  0.7.2, whose backup jobs also run on a machine that databases have filled, and leave the replica that they read running.
  - With several instances a commit is on the disk of the primary before it is answered (`sync_binlog=1`). Before, a power cut of its
    machine could take the last answered commit, and replicas could miss later writes without an error. It costs one more flush of the
    disk: in a test a single writer got half as many commits a second, and 16 writers 30 to 45 % fewer.
  - A replica that can no longer follow the primary is made again from a backup, in a database with several instances and backups.
    Turning backups on later brings this too, and restarts the instances one after the other.
  - The copy that a backup or a restore makes on a machine's system disk has a limit, and with half of the disk as the limit the
    jobs run one after the other there. Before, a large one could fill the disk. A backup may take 12 hours; before, it was stopped after one.
  - A restore goes to a machine that has room for the new database. Before, its volume could be made on a machine without room, and
    the database waited there for ever. Such a copy is not repaired: delete it and restore again.
  - The memory is used: half of it is the buffer pool, unless you set another size. It was 128 MiB at every size.

### Changed

- MariaDB runs 11.8.10 and 11.4.14 on 0.7.0, pinned by digest, as is its proxy.
- **On 0.7.0 a MariaDB database whose replica has an error refuses a restart, a resize, new parameters, a larger disk and another
  chart with `409` until the repair of that replica has begun**, about five minutes after the error, also while another replica is
  being repaired. Such a change would stop the repair for good ([details](docs/managed-dbaas.md#actions-a-database-does-not-take-now)).
- A larger disk restarts the instances of a MariaDB database with several instances and backups on 0.7.0, because the limit of
  the logs follows the size of the disk. The storage dialog says so, and says it for MySQL, which can restart too.
- A MariaDB database goes back to the default of 20 GiB for the copy of its backups when `config.database.mariadbStagingGi` is
  taken off the provider (`0` or `null`), with the next change of its backups or its chart. It kept the old figure.

### Fixed

- **Saving the provider's form for the databases of a managed-services platform keeps the platform's backup store.** The form left out
  what the platform had written beside the endpoint. The portal then refused every action on the databases of that provider, until the next apply.
- **The largest MariaDB database that the settings page names holds for every disk of the `dbaas` machines.** Each run of a platform
  that runs MariaDB writes half of that disk to the databases provider as the room for the copies of a backup, and follows a later change of it.
- **The backup jobs of a MariaDB database take the provider's tolerations** (chart 0.7.0), as its instances do. Behind a taint they waited
  for ever, unless the cluster gives the pods of the namespace the toleration, as a managed-services platform does.
- **A MariaDB database takes as many connections as `max_connections` says** (chart 0.7.0). `app` had 20 at most, a customer's
  own user 10, and the proxy stopped at 1,024.
- **Binary logs of a MariaDB database with several instances and backups are cut** (chart 0.7.0). They go after three days, and
  on 11.4 and 11.8 also when they take more than a fifth of the disk. Before, they stayed until the disk was full. They still
  stay while no replica is connected, and in a database without backups, where a replica that was away needs them.
- **A MariaDB database that moves to a newer series gets its system tables upgraded** (chart 0.7.0).
