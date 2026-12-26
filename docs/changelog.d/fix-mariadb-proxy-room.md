### Upgrade notes

- **A site that updates and does nothing keeps the proxies of its MariaDB databases as they are**, until you move a
  database to chart `database-cluster` 0.7.3 (`bump-chart`). That move restarts the database as the one to 0.7.0
  does. From 0.7.2 it restarts no instance and only replaces the proxies, which closes open connections once.
- **Moving a FerretDB database to 0.7.3 replaces its frontend**, which closes open connections once. 0.7.3 changes nothing for the
  other engines. A MariaDB database on it needs Kubernetes 1.31 or newer.
- **A database whose chart is a range, such as `0.7.x`, does not wait for you.** It takes 0.7.3 as soon as that is published, and its open
  connections are closed once. ProxCloud pins one exact version unless somebody wrote a range on the provider.
  `GET /api/v1/admin/service/{id}/db-clusters` lists the pins.
- **A replica that already waits for memory is not freed by the move of its own database.** Look first which database's
  proxy has the room, and do not delete the only proxy of a database
  ([what to do](docs/managed-dbaas.md#a-mariadb-replica-that-waits-for-room)).

### Fixed

- **The loss of a machine no longer keeps a MariaDB database away for six minutes because of its proxies** (chart `database-cluster` 0.7.3).
  When both proxies of a database were on the lost machine, nobody could write for about 350 seconds, although another instance had taken over
  after 75. With the proxies on two machines it was 88 to 156. The two now go to two machines where both have room, and leave a lost
  machine after 30 seconds, not after 300; so does the frontend of a FerretDB database. On a local cluster new proxies were ready 75 to 93
  seconds after the machine of both was stopped hard ([details](docs/managed-dbaas.md#when-a-database-machine-is-lost-mariadb)).
- **A MariaDB replica finds its room again far more often after the loss of a machine** (chart 0.7.3). Each proxy
  asked for 1 GiB of memory and 250m CPU, so a database of 1 GiB with three instances asked for 5 GiB. A proxy that
  moved to another machine could take the room of a replica there, which then waited for ever. A proxy now asks for
  64 MiB and 100m CPU. Leave that much free on each machine for every proxy that can move there: nothing keeps the room of a replica.
- **The proxy of a MariaDB database may take 3 GiB of memory and 2 CPUs** (chart 0.7.3), where 300 stalled transfers could take it over its 1 GiB, and all
  its connections were cut. 250m CPU slowed it down from about 6,000 short queries a second on. 5,000 stalled transfers at a time are
  still too many ([figures](docs/managed-dbaas.md#a-mariadb-database-from-chart-070)). Where somebody set `mariadb.haproxy.memoryGi` or
  `cpu`, that stays the request and the limit.
