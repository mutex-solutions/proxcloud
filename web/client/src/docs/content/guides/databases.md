# Databases

**Platform → Databases** lists your managed databases. This page says what one and several instances do when something fails. Which engines your location offers, and with how many instances, is on the create form. Most of this page is about PostgreSQL and MariaDB. **Kafka, OpenSearch, Valkey, FerretDB and MySQL differ: read [Other engines](#other-engines) before you create one.**

## Allowed CIDRs

Enter only the sources your applications connect from. Leave the field empty to allow all sources. A restore into a new database does not copy the list of its source: enter it again.

**ProxCloud maintenance access** shows the addresses your operator configured for updates and checks. Changes may take time to apply. These settings also cover read endpoints and dashboards. You still need a password.

If **Update system image** says ProxCloud could not reach the database, ask your operator to check **Platform addresses** and the route to the database. You do not need to change your list.

For applications on a [connected private network](/docs/guides/networks#connect-two-networks) at the same location, add the application's network range to **Allowed CIDRs**. From another location, use the database's public endpoint and allow the source address it sees.

## One instance or several

- **One instance** is one copy on one machine. If that machine fails, the database is away until the instance runs again on its disk. Nothing takes over.
- **Several instances** are one that takes the writes and others that follow it. If the machine of the first one fails, one on another machine takes over at the same address. Until then nobody can write, and open connections are cut. With PostgreSQL this is about a minute and a half. When the platform's component that switches the instances was on the same machine, expect half a minute more if your operator runs the platform in release 0.18.0 or newer, and six minutes or more in all if it is older. With MariaDB plan for more: in some tests nothing took over, and nobody could write until the machine was back.

Where a location can put several instances on one machine, the create form says so. Such instances stop together, and when all of them do, nothing takes over.

A FerretDB database is reached through one more part that runs once, with any number of instances. If its machine fails, nobody can connect until that part runs on another one, even when no write is lost.

Your application must reconnect, and should keep trying. [What stops when](/docs/guides/high-availability) has restarts and platform upgrades, and how to get more instances.

## What a failover can lose

A write is *confirmed* when your database answers that it is stored. After the sudden failure of the instance that takes the writes, the one that takes over may not have the last confirmed writes:

| Engine | Several instances |
|---|---|
| PostgreSQL, FerretDB with three instances | Loses no confirmed write when one machine fails while the other two instances are up. Each write waits until a second instance has it, so it takes longer than with one instance |
| PostgreSQL, FerretDB with two instances | Can lose the last confirmed writes |
| MariaDB | Loses no confirmed write while a second instance answers. After 10 seconds without one, writes are confirmed without it |

When more fails at once or shortly after another failure, confirmed writes can be lost with every engine. **Several instances do not replace backups**: a deleted table is deleted on all of them.

This holds for PostgreSQL and FerretDB from version 0.6.2 of the platform's database chart. The database's page shows its version in the row **Platform**; after an update it holds once the update has finished. With a lower one the last confirmed writes can be lost with three instances too; your operator can move the database.

A restart, a new size or a new version of a PostgreSQL or FerretDB database loses no confirmed write.

### If writes hang

PostgreSQL and FerretDB with three instances normally confirm a write only when a second instance has it. If both others fail, writes wait and mostly go on by themselves after some minutes. **From then on the first instance confirms them alone: they can be lost if it fails too before another one has caught up.** If one fails while the other does not follow the first one, writes wait until one of them follows again. If the page names instances that do not follow, rebuild one of them. Ask your operator when writes hang for longer.

### An instance that does not follow

After a sudden power loss one instance of a PostgreSQL or FerretDB database can be left with data that went another way than the first instance's. It cannot catch up by itself. The database's page then names the instance, since when it does not follow, and why. This can take five minutes, and an instance that looks healthy and only misses changes is not always found.

Press **Rebuild** next to it to replace that one instance with a new copy of the first one. Writes that only the old copy has are lost. The other instances keep serving. The first instance is never rebuilt, and nothing is deleted while it is not ready.

**With backups**, the first instance keeps its recent changes for one that is behind, but not without end. An instance that falls too far behind reads them from your backups, some minutes behind the first one. The page names it, and **Rebuild** makes it a full copy again. If you use a replication slot of your own, for example to copy changes to another system, the same limit holds on a database with several instances: keep its reader running.

**Without backups**, the first instance keeps every change until the other one has it, so the disk can fill while an instance does not follow. Rebuild the instance, or grow the storage. Once backups are on, the first instance keeps less.

### If you prefer faster writes

On PostgreSQL with three instances, `SET synchronous_commit = local` in a session, or `ALTER ROLE <your user> SET synchronous_commit = local` for a user, confirms its writes before a second instance has them. A failover can then lose the last ones.

## When the disk is full

The page of a PostgreSQL, FerretDB or MariaDB database shows **Disk in use** under **Details**, for each instance. From 85 % on it warns, with the button **Grow storage** beside the warning. The figure is read every five minutes, so a large import can fill the disk before the page says it.

When there is no room left, writes that need some fail while reads still work. The status can stay `READY` meanwhile; the page says that the disk is full. Grow the storage then: writes work again once the disk is larger.

**Not known** means that the disk could not be measured, not that it is fine. Some locations do not measure it at all: watch the size of your data yourself there. After you grew the storage it says so too, for up to 15 minutes, until the larger disk is measured: do not grow it again for that, also when some writes still fail in the first minutes.

A PostgreSQL or FerretDB database whose disk stays full stops in the end. Its page then says so, with the button **Grow storage** beside it. Enter a larger size: the database goes on by itself, usually within a few minutes, and nothing that was confirmed is lost. You pay for the larger size from then on, and storage cannot be made smaller again.

If the page still says that the disk is full some minutes later, open the dialog again. It takes the same size once more when the first try did not reach every disk; otherwise it tells you to choose a larger one. If growing is refused, the message says why, and the size you pay for stays as it was, unless the message says that the new size is stored.

To grow before that happens, turn on **Autoscale** with a largest storage size, where your location measures the disks.

## PostgreSQL extensions

Open the PostgreSQL cluster, choose **Extensions**, then choose the **logical database** your application uses. The list includes databases that accept connections and grant `CONNECT` to the login used by the console. An extension enabled in `app` is not enabled in `postgres` or in another database. **Refresh** also shows changes you made with SQL.

- **Enable** installs the version and schema PostgreSQL chooses. For example, look for `vector` for vector search or `pg_trgm` for text similarity. The list depends on the running image. If `earthdistance` needs `cube`, select the checkbox to install both, or cancel and enable `cube` separately.
- **Disable** removes the extension’s functions, types and operators. Applications that use them will break. Check your application first and make a backup. PostgreSQL refuses to remove an extension if other objects depend on it. For example, a column of type `vector` must be migrated before you can disable `vector`. The message names the objects PostgreSQL found. It cannot identify queries in your application.

These changes need no restart. Replicas follow the writer, and restoring a backup brings back the database’s installed extensions. If the source uses `pg_cron`, its jobs are paused in the new database until you have reviewed and resumed them, so that they do not run twice. With the `app` login only trusted extensions are available, and you cannot remove one owned by another role. Extensions that need preload are not controlled by these buttons, but by **Cluster settings**.

### PostgreSQL cluster settings

**Cluster settings**, above the list of extensions, covers all instances and all logical databases. A project manager can switch query statistics, pgAudit, PostGIS and `pg_cron` on or off there for a running PostgreSQL 18 cluster. Only what your location offers for the cluster can be switched on. An option that is on and no longer offered can still be switched off. The API action is `SET_POSTGRESQL_OPTIONS`.

1. Turn on backups and wait until one is completed.
2. Choose **Edit cluster settings** and select everything you want to change. One request takes one restart of all instances, one after the other, and open connections close.
3. For `pg_cron`, choose the **Scheduler database**. Jobs run only from this logical database.
4. Choose **Apply and restart**. **Pending** means that not every instance has the setting yet, **Applied** that all have it and the writer can use it in the selected logical database. After **Failed**, clear the option again under **Edit cluster settings**: that works while the database is not ready and needs no backup. After **Unavailable**, or when clearing it is refused, ask your operator.
5. PostGIS and `pg_cron` are only packages at this point. Enable the extension in the list below, `pg_cron` in its scheduler database.

Before you switch PostGIS or `pg_cron` off, or choose another scheduler database, disable the extension in every logical database that has it. The change is refused while one still uses it, and the message names it.

**Pause scheduled jobs** stops `pg_cron` from starting jobs, without a restart. In a restored database the jobs are paused. Look at `cron.job` there and remove what must not run twice, then clear the checkbox and confirm that you reviewed the jobs. Pausing and resuming also work while the database is not ready, as long as an earlier change is applied.

An **Installed** version shows SQL objects in this database, not a running startup feature. On the supported stock PostgreSQL 18.7 image with an amd64 writer, a login with sufficient privileges can install `pg_prewarm` 1.2 for manual cache warming. Installing it does not run a cache warmup or enable automatic startup warming. No database restart is requested.

### PostgreSQL query statistics

If your location offers **PostgreSQL query statistics**, turn it on when creating an empty PostgreSQL 18 cluster, or later under **Cluster settings**. It is off by default. CloudNativePG preloads `pg_stat_statements` on every instance and manages its SQL objects in connectable databases, including `template1`. The Extensions tab shows the selected database’s installed version when it is ready.

In **Extensions**, select a logical database. **Read statistics** appears when the writer has loaded the extension and the console's database login can use the installed function. If it is still unavailable, refresh the list to check again. The console shows up to ten query IDs ranked by total execution time on the writer, with calls and mean execution time. It does not read query text. To inspect query text directly in PostgreSQL, use the `pg_stat_statements` view; privileged database roles can see other users’ statements. Statistics are local to each instance, not replicated. The counts can change after failover and are not recovered as database data. A physical restore inherits the configuration; it does not let you choose another one while restoring.

If the platform cannot reach the database, ask your operator to check **Platform addresses**. You can also connect to the writer under **Connection**, select the right database in your SQL client and check its current state:

```sql
SELECT name, default_version, installed_version
FROM pg_available_extensions ORDER BY name;
```

To enable `pg_trgm`, run `CREATE EXTENSION IF NOT EXISTS "pg_trgm";`. To disable it after checking your application, run `DROP EXTENSION "pg_trgm" RESTRICT;`. If PostgreSQL refuses, resolve the dependency instead of forcing removal.

### Remove a PostgreSQL user

Take the user off the list under **Databases & users**. The old password stops working within about a minute while the database is running, usually after some seconds, and the user loses the access to databases that you gave it here. Until that is done the page shows the user under **Being removed**. If the database is away, the removal goes on when it is back.

- **Tables and other objects the user owns stay**, and so does all data.
- **Open connections end a few minutes later**, when the platform can reach the database. If it cannot, they stay until they close. To end them at once, run `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'old_user';` with the login under **Connection**, or restart the database.
- **You can add the name again at any time.** The user gets a new password, which works at once.

**Can still sign in, not managed here** lists users that are in the database but not on your list. There are three reasons: you removed them before your platform had version 0.20.0, when a removed user could still sign in; the database was restored from a backup, which brings back users you removed since; or somebody made them with SQL. Look through the names and choose **Remove** for each one that should not have access. It can no longer sign in, and its connections end. The platform removes none of them by itself.

If the page says that the database could not be reached, look yourself:

```sql
SELECT rolname FROM pg_roles WHERE rolcanlogin;
ALTER ROLE "old_user" NOLOGIN PASSWORD NULL;
```

The first line also shows `postgres`, `app`, `streaming_replica` and the users on your list. Do not change those.

## MariaDB

Where your location offers startup plugins for your MariaDB 11.8 cluster, the **Plugins** tab shows them for **all instances**: `locales`, `metadata_lock_info` and `query_response_time`. Choose **Edit cluster settings**, select the whole set you want and choose **Apply and restart**. All instances restart one after the other and open connections close. A plugin that you clear is removed, also one that your location no longer offers. The status is **Pending**, with the number of instances checked so far, until every instance runs the requested set. Then it is **Verified**. **Failed** means that an instance cannot start with it. While the status is **Pending** or **Failed** you can clear plugins, also when the database is not ready, but not add any.

Some things work differently for a MariaDB database:

- **Backups are full copies, and nothing between two of them is saved.** What you write after the last backup is not in any. A new database is backed up every day at 02:00 and keeps backups for 7 days. On most locations a schedule runs once a day at most and backups are kept for 7 days at most. There, **Back up now** takes one backup at a time, and none while three backups from the last 24 hours are there, scheduled ones included. When a request is refused, the page says why and from when on you can try again.
- **Backups work up to a certain size of the data.** The page says about how many GiB when you create the database, when you enlarge its storage and under **Backups**. With more data a backup can fail. The database itself goes on, but then it has no new backup, so look at **Last good backup** and make a dump yourself.
- **A restore makes a new database from one backup.** [Below](#restore-a-mariadb-backup) is what comes along and what does not.
- **The number of instances cannot be changed.** Choose it when you create the database. To get from one instance to more later, create a new, empty database with more instances and copy your data into it with a dump, for example with `mariadb-dump`. **A restore does not get you there**: a backup of one instance starts one instance only. The new database has a new address, and it lacks what is written after the dump. Move your application, then delete the old database: until then you pay for both.
- **A new password is shown once the database takes it**, usually after a few seconds and within a minute. It needs all instances of the database ready. If none is shown, the page says what holds: nothing was changed, or your old password is back and was checked, or it is being put back and could not be checked yet. In the last case, try the old one after a few minutes, and set a new password again if it is refused. Until it is checked, the page shows no connection details.
- **A user you remove is deleted from the database.** Its open connections stay until they close.
- **The version cannot be changed.** To move to another one, copy your data into a new database the same way.
- **The memory is used without a setting.** From version 0.7.0 of the platform's database chart (the row **Platform**) half of it caches your data, unless you set `innodb_buffer_pool_size` yourself, and `max_connections` is the only limit on connections. On an older version the user `app` can open 20 connections and a user you made 10.
- **A replica that loses its place is made again by itself**, from version 0.7.0 on, when the database has backups. It is away meanwhile; the instance you write to goes on. For most errors this begins after about five minutes. Until then the console refuses to restart the database, to resize it or to change its settings, because that would stop it: try again a few minutes later. If your database shows that not all instances are ready and nobody can write, ask your operator at once: when the instance you write to goes away while another one is broken, the database can stay read-only until your operator acts. The backup taken for it stays in your list. If the database is too large for a backup at your location, this does not work: the replica stays away and the database does not become ready. Ask your operator then.
- **Several instances without backups fill their disk over time.** Each keeps a log of every change, so that an instance that was away can catch up. With backups the log is cut from version 0.7.0 on, after three days or at a fifth of the disk (on 10.11 only after three days). Turn backups on, which restarts the instances one after the other, or watch the disk. With backups, growing the storage restarts them too, one after the other: open connections close, and nobody can write for a short time. Grow it before the disk is full, or turn on **Autoscale** with a largest storage size where your location offers it: once an instance has stopped for want of room, the console can refuse a larger size for about five minutes, and the new size waits until that instance has been made again.
- **Take a backup before you remove a logical database.** Removing deletes the data. **Back up, then remove** takes a new backup, waits until it is completed and removes only then. Keep the window open: when you close it before that, nothing is removed. Nothing is removed either when somebody else changed the databases or users in the meantime, or when the new backup could not be restored at this location. The window says which of the two it was. **Remove without a backup** removes at once. To get the data back, restore that backup into a new database while it is still kept.
- **Deleting the whole database ends the use of its backups.** They cannot be restored from the console once the database is gone. If you may need the data, restore one into a new database first, or make a dump. If you deleted a database by mistake, act at once: through the API a restore from it still works for some minutes, until the platform has cleaned up after it. On most locations the backup files themselves are removed later: after as many days as the database kept its backups, and about two more. This holds for PostgreSQL and FerretDB too.

**Last good backup** stands in the list of databases, on the database's page and under **Backups**. It is the start of the newest backup that is in the store:

| It says | Meaning |
|---|---|
| Only a time, such as "5h ago" | The last run went well, or one is going on |
| "overdue" | The database is backed up every day, but the newest backup is older than two days |
| "the last run failed", in red | The reason stands under **Backups**. A run is tried several times, so look again some minutes later. If it stays, ask your operator |
| "None yet" | There is no backup yet |
| "Not known at the moment" | The store does not answer. That does not mean that your backups are gone |

The **Backups** tab lists the backups that are in the store. The name of each has the time (UTC) at which the copy started. A run that is still going, or that failed, stands above them.

- **A new schedule takes one backup at once.** The backups you have stay until they are older than the days you chose.
- If the console says that the schedule cannot change yet, your operator has to update the database's platform version first. You can still take backups and change how long they are kept.
- If the list cannot be loaded, the store does not answer at the moment. That does not mean that your backups are gone.

If your operator no longer offers MariaDB, you cannot create a new, empty database of it. The ones you have go on, with their backups. **Restore** under **Backups** still makes a new database from one.

### Restore a MariaDB backup

Press **Restore** next to a backup under **Backups**. Or, where MariaDB is still offered, choose the database under **Restore from a backup** in the form for a new database, then the backup. Both create a new database with an address of its own. The old one keeps running, and you pay for both until you delete one.

- **You get the data of that backup, and nothing newer.** No change made after it is included, also not with several instances.
- **A backup of one instance starts one instance only.** The form then offers no more and says so. A backup of several instances can be restored into one or into several. For a database from before your platform's version 0.18 it is not always known how many instances it had; such a backup starts one.
- **The other database users come along with the passwords they had when the backup was taken**, also users you have removed since. **Databases & users** of the new database starts empty, although they are all there. Remove the ones you do not want, or give them a new password, with SQL as `app`. `app` gets a new password, which is under **Connection**. Leave the account `root` alone: the platform signs in with it.
- **The version stays the same.** Give the new database at least the storage of the old one. Database settings that you changed start at their defaults.
- **The old database must still exist**, because the new one starts with its internal password.
- **When the console refuses to create it**, because the backup has left the store or the store does not answer, nothing is created and you pay nothing. Choose another backup, or try again.
- **Once it is created you pay for it, also when the restore does not finish.** The backup must stay in the store until the new database is ready. If it expires before that, the database may never start or may have older data, and its page says so. So choose a backup that is kept for some days more.

Check the data in the new database before you move your application or delete the old one. Delete a new database that does not become ready or has the wrong data: until then you pay for it.

## Other engines

Your location has these only when its operator added them. Each was tried on a test cluster with one instance and with three:

| Engine | Choose | What to know |
|---|---|---|
| Kafka | Three brokers | Loses nothing that a producer sent with `acks=all` when one broker fails, if the topic has three copies and `min.insync.replicas` 2: the default for a topic made while the database has three brokers. Topics made with one broker keep one copy when you add more. Brokers cannot be removed again: after a try all three still run, and new topics get one copy, which is lost with its broker. Enter the sizes under **Configuration** as plain numbers of bytes: `1048576`, not `1MB`. A new password works after about a minute. There are no backups, and the connection is not encrypted: only your password is protected |
| OpenSearch | Three instances | Loses nothing of an index that has a replica, which is the default. With one instance a new size or setting never takes effect, and after a new version the database takes no new index. You cannot go back from three to one. There are no backups, and the storage cannot grow. After a delete your data stays on its disks until the last database of your project at the location is deleted |
| Valkey | One instance | Use it as a cache only. When it fails, or its memory is full, it starts again without its last writes. It does not remove old keys to make room: the settings `maxmemory-policy` and `maxmemory-samples` have no effect. With several instances nothing takes over and many writes are refused. There are no backups, and the password cannot be changed |
| FerretDB | One instance, with backups | With three no confirmed write was lost, but when a machine failed, writes went on only once it was back, and the database can be one instance short for half an hour after that. There are no settings, and `createUser` is refused |
| MySQL | Do not use it for now | Its backups fail. A restored database can be empty and still say `READY`, so look for your data before you rely on it. With one instance it does not come back after a restart or a new size until your operator repairs it. After a delete your data stays on its disks until the last database of your project at the location is deleted |

If you have one of these with another number of instances, ask your operator before you change it.

## Connections from a database to other systems

A database can connect out itself, for example with `postgres_fdw`, `dblink` or a subscription. Your operator can limit this to public IPv4 addresses and the other databases of the same project. Then:

- **A server in your project's private network cannot be reached from the database.** Let an application or a scheduled job in your project copy the data.
- **Another database of the same project** is reached at the name `<id>-lb` with its usual port, not at the address on its page. The ID is on the page of that database.

Connections from your applications to the database are not affected.

## Connections that are silent for long

A connection on which your application sends nothing does not notice when the database's machine is gone or its address has moved. The database's side checks a silent connection after a minute and closes a dead one after about 90 seconds (PostgreSQL and MariaDB, from version 0.6.3 in the row **Platform**). Your application's side has to check as well. Turn on TCP keepalive in your driver or pool: for PostgreSQL clients add `keepalives_idle=60 keepalives_interval=10 keepalives_count=3` to the connection string. Without it a waiting client can take hours to notice.
