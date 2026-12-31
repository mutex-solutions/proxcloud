# Managed PostgreSQL versions and images

Which PostgreSQL images the managed databases run, why an existing database keeps its image, and how to move one.

## In short

- A **new** database of 15, 16, 17 or 18 runs a CloudNativePG `standard` image on Debian 13 (trixie), pinned by digest.
- A provider that pins a `database-cluster` chart before 0.6.0 makes **no** new PostgreSQL database (`409`), because that chart
  has only the images on Debian 11. A managed-services platform pins a newer one. On a site of the installer, run `make services`
  and then `make upgrade`, which moves the provider it registered. On a provider you registered yourself, set the chart version in its
  settings. The databases that exist keep their chart and image, and can still be restored.
- A new database of **14** is refused: PostgreSQL 14 has been out of support since 2026-11-12.
- An **existing** database keeps its image, on Debian 11 (bullseye), until its owner presses **Update system image** on the
  database's page ([what that does](#update-in-place-the-owner)). No portal upgrade, chart bump, restore or version upgrade
  moves it to another Debian release. The old image gets no more fixes.

## Images

`postgresql.osBase` in the values of the `database-cluster` chart selects the map
([`_helpers.tpl`](../deploy/charts/database-cluster/templates/_helpers.tpl)). The portal writes `trixie` on a new
database when the provider pins chart 0.6.0 or later. The installer still offers 17 and 18 (default 18).

| Major | New database (`osBase: trixie`) | Index digest | Existing database (no `osBase`) | Index digest |
|---|---|---|---|---|
| 14 | refused | | `14.23` | `sha256:a946c767823fdf19513b94e8add693bc01baf5978ed30726264872046cd8a3b5` |
| 15 | `15.20-standard-trixie` | `sha256:d49d3aeeefb86de3a8ea68362122ba9f678922a341d310aedd7738a53077c22e` | `15.19` | `sha256:11274300143f02d369ea2ff6082b028b6b662915f06bf59f26b808b53823475a` |
| 16 | `16.16-standard-trixie` | `sha256:d113a4d06ea216c8a52a971f538f73008a94c5ddcc717617c5496b3ea6501264` | `16.15` | `sha256:34cd4159d07b3410a1b29da35072e2e927a0905e717a61afa3814624a2e8859a` |
| 17 | `17.12-standard-trixie` | `sha256:dc2d793bc3dcadc6b956ebe666f0f16e56e8112feda6d3940b9f7d6f37cd7e8b` | `17.11` | `sha256:70664ebcfa1100361b5bdc28bbf06fdbe08db2dc4ad7bd14de33c5e05fe8ea8e` |
| 18 | `18.7-standard-trixie` | `sha256:098d55e73d851849dc7eb0cc4d7f2c93c33c57696bcccccedbde746641e21b54` | `18.6` | `sha256:899d3ed526b659d77935dde0e6bf2d69dbbf17d3d8c6486ca8cfd04bd3c18533` |

All are `ghcr.io/cloudnative-pg/postgresql`, read from the registry on 2026-12-22. The right-hand images stay named by
tag alone: CloudNativePG restarts a database when the image name changes, even to the same image.

What the two sets have in common, and what differs (package lists published with the images):

| | Existing (`system`, Debian 11) | New (`standard`, Debian 13) |
|---|---|---|
| Architectures, user | amd64 and arm64, user 26 | the same |
| PGAudit, Failover Slots, all locales, contrib | yes | yes |
| pgvector | 0.8.6 | 1.0.0 |
| glibc / ICU | 2.31 / 67 | 2.41 / 76 |
| Time zones (`pg_timezone_names`) | 2026b, with the old names | 2026f, without 113 old names ([below](#time-zones-ciphers-and-rounding)) |
| Last digit of `atan2`, `asin`, `tan` and others | glibc 2.31 | differs ([below](#time-zones-ciphers-and-rounding)) |
| Ciphers and digests of pgcrypto | all | no `bf`, `des`, `cast5`, `md4`, `whirlpool` ([below](#time-zones-ciphers-and-rounding)) |
| Barman Cloud binaries | yes | no; the chart backs up with the barman-cloud plugin, which brings its own |

**The old tags will go away.** Upstream no longer builds the plain tags (`18.6`, `17.11`) and
[announces](https://github.com/cloudnative-pg/postgres-containers#deprecated-rolling-tags) that it will remove them. A
database whose pod then starts on a node without the image cannot pull it. Until the databases are moved, a site can
keep a copy of these images in a registry mirror for `ghcr.io`.

## Why an existing database does not move by itself

PostgreSQL takes the sort order of text from the operating system (glibc) or from ICU. Another Debian release has other
versions of both. An index on text built with the old order can then miss rows or accept a duplicate in a unique column,
with no error. Upstream says the same: a change of base is a
[manual operation](https://github.com/cloudnative-pg/postgres-containers#automated-updates-with-renovate), and a major
upgrade is supported only
[between images of the same distribution](https://cloudnative-pg.io/documentation/current/postgres_upgrades/).

Tried on 2026-12-24 with the images above, 15 to 18: one data directory each, made on Debian 11 and opened on Debian 13. The
text begins with every character up to U+15F8F. `amcheck` read each index in full:

| What the index sorts by | On Debian 13 |
|---|---|
| `C`, the default of every database this platform makes; `POSIX`, `ucs_basic`, `citext` | valid |
| ICU: `en-x-icu`, `unicode` (16 and later) | **broken** |
| glibc: `C.UTF-8` | **broken** |
| glibc: `en_US.utf8` | an index on the column was valid, one on `lower()` of it was **broken** |
| One of these inside a condition, an expression, a type, a function or an operator | **broken** |

After `REINDEX DATABASE` all indexes were valid, but [not the partitions and constraints](#update-in-place-with-a-reindex-the-operator).
HNSW and IVFFlat indexes of pgvector 0.8.6 gave the exact answers on 1.0.0, before and after `ALTER EXTENSION vector UPDATE`.
So a database that only uses `C` can change its Debian release in place, and ProxCloud looks into it first.

### Time zones, ciphers and rounding

Four more things come from the operating system, tried in the same way. The names of time zones and the ciphers also meet a
[copy](#copy-into-a-new-database), because every new database runs Debian 13:

- **113 old names of time zones are gone** ([each with its present name](../internal/cloud/dbaas/systemimage_zones.txt)), among
  them `Asia/Calcutta`, `Asia/Saigon`, `Japan`, `Singapore`, `US/Eastern` and `Europe/Kiev`, and all names under `posix/`. A client
  that signs in with one is refused (`invalid value for parameter "TimeZone"`), and `AT TIME ZONE` fails. A database or role whose
  `TimeZone` is set to one goes on **in UTC with only a warning**, and stores local times wrong. **Some do not fail**: names
  like `EST5EDT` are read as a rule and give other times for past years (12:00 UTC on 1970-04-10 was 07:00, is 08:00), and
  `AT TIME ZONE` takes `CET` or `EST` as an abbreviation, as before.
- **The rules of some zones differ** (America/Edmonton, Africa/Casablanca and others). An index on days in
  America/Edmonton, built on Debian 11, found 25 rows for 2026-11-01 on Debian 13, and a read of the table 24.
- **pgcrypto has no `bf`, `des`, `cast5`, `md4` and `whirlpool`** (OpenSSL 3.5 without its legacy provider). `decrypt` and
  `pgp_sym_decrypt` of a value encrypted with one fail, so read such values and encrypt them again with `aes` before the
  move. `3des`, `aes`, `md5`, `sha1`, `sha2` and `crypt()` with `gen_salt('bf')` work on both images.
- **Some mathematical functions round the last digit differently** (glibc 2.31 and 2.41), among them `atan2`, `asin`, `acos`, `tan`,
  the operator `<@>` of earthdistance and the spherical distances of pgvector. An index on `atan2(lat, lon)` missed rows, and a unique
  one on `atan(lat)` took duplicates.

What follows from the rule:

- `bump-chart` from chart 0.5.1 or later to 0.6.0 changes neither the image nor the pod of a PostgreSQL database. From
  0.5.0 it takes the last patch release on Debian 11, as 0.5.1 did.
- A **restore** is a physical copy: the new database takes the base of its source. When the source was updated in place, a
  restore to a time before the update takes the old image, as the database was then, with the notice and the button; a
  restore to a later time, or without one, takes the new image. If ProxCloud rebuilds indexes, the cutoff is the database's
  time after the last old index was removed, before the first build. Until then a restore that the job allows takes the old image, and only to a time that has passed.
  Without a rebuild, while an instance still runs the old image, only a time before the update is taken (`409` otherwise).
  When the source is gone, or the provider pins a chart older
  than the source needs, the restore is refused with `409`.
- `UPGRADE` to a newer major stays on the Debian release the database has. It waits (`409`) while a system image is updated.
- A database on Debian 13 cannot be pinned back to a chart before 0.6.0 (`409`).

## PostgreSQL 14

A create answers `400` with `errors.details.reason` = `version_retired`, also when the provider's catalog still lists
14. The services list names such versions in `databaseEngines.postgresql.retiredVersions` and leaves them out of
`versions`. An existing 14 keeps running, takes scheduled and manual backups, and restores into a new 14, with or
without 14 in the catalog.

## Move an existing database

The database's page in the console and `GET /api/v1/admin/service/{id}/db-clusters` carry a `notice` for every database
that gets no more fixes where it is.

### Update in place (the owner)

**Update system image** beside the notice, or the action `UPDATE_SYSTEM_IMAGE` of the API. Same major version, same data,
same address. PostgreSQL 14 has no newer image, so it is not offered there.

1. **ProxCloud looks into every logical database** as the account of the connection info (30 seconds in all; 6 seconds
   for a database of 3,000 tables with 12,000 indexes in the test). Indexes, partition keys, `CHECK` and `EXCLUDE`, generated
   columns, row filters of publications, and the types of all these may use only what is
   [proven](#what-passes-and-what-is-refused) not to depend on the operating system. A `TimeZone` setting of a database or a
   role must be an offset or a name that both images know, and no other session may be building an index at that moment.
2. **Something else found: nothing is changed yet.** The dialog lists the objects that block the update (up to 20, with
   reasons) separately from indexes ProxCloud can rebuild. A single blocker stops the whole update. For the blockers,
   drop the indexes, constraints and generated columns, update, and create them again when the page no longer says that the
   update runs. Stop the application's writes while a unique index or a constraint is missing: PostgreSQL refuses to create
   it again over duplicates. Take a table with a row filter out of its publication and run `ALTER SUBSCRIPTION … REFRESH PUBLICATION`
   at each subscriber; after the update empty the table there, put it back and refresh again, which copies it. A partitioned
   table, a type that a column uses, and a logical database with a collation of its own must be [copied](#copy-into-a-new-database). An operator who can stop the application can also [reindex](#update-in-place-with-a-reindex-the-operator).

   **Only rebuildable indexes left?** Check **Rebuild these indexes for me** and press **Update and rebuild**. Review the
   database, index, table and size of each entry. If the list changes you must confirm again. Only a valid, ready, ordinary
   index in the default tablespace owned by the connection role qualifies. It cannot be unique, clustered, a replica identity,
   part of a constraint, on a partition or partitioned table, owned by an extension, needed by another object, or built with an
   operator class of your own.

   ProxCloud tries the predicate and expressions on up to 100 rows each, with the empty `search_path` it uses to create
   indexes. For a partial index it looks for rows that match the predicate, even at the end of the table. The dialog says
   when there are no such rows to test. A failed check blocks the update. If a function calls another without its schema,
   use `public.clean(…)`, for example, or give the function a `SET search_path`.

   ProxCloud saves the definitions, storage options, column statistics targets and comments, then drops the indexes concurrently.
   It checks every logical database again and changes the image only if nothing blocks it. **The indexes stay absent until every
   instance runs the requested image.** Searches may be slower, but a replica cannot use an index built in the old order.
   If the check stops the update or the operator takes it back, ProxCloud waits for every instance to run the old image instead.

   **After 30 minutes** the page names the missing indexes and directs you to your operator. The job keeps waiting but releases
   its hold on restores, major upgrades and other image updates. The [usual checks](managed-dbaas.md#actions-a-database-does-not-take-now)
   still apply. Do not change the schema during the rollout. Deleting the database ends the job.

   On the new image ProxCloud removes any copies it finds under the approved names or saved object IDs before it starts building.
   After that, if you create a matching, valid index yourself, ProxCloud keeps it, restores its statistics targets and comment,
   and runs `ANALYZE` after the last index on the table. It removes an invalid build before trying again.

   You can close the page. After a restart the job resumes from its saved steps. If a build fails, the page names the missing
   index and the reason, and the others are built. Fix the cause, for example by growing storage, then use **Create again** or wait for the
   automatic retries. **Show definitions** lets you copy the SQL. While the job waits for the image, the API action `GET_INDEX_DEFINITIONS` has it. **Leave it out** gives up on that index and is available only
   while all instances run the requested image. If the table, column or logical database is gone or something else has the
   name, the page shows the index as not rebuilt. When an
   index with that name is there from before the update, run `REINDEX INDEX CONCURRENTLY` on it: it can have the order of the old image.
3. **Nothing found: one change of the database's Application** (`postgresql.osBase`), and the provider's chart in the same change
   when it is newer. CloudNativePG restarts the database on the new image: one instance is away until it runs, with several the
   replicas go first. From chart 0.6.2 one of them then takes over; before, the primary restarts in place, and its machine
   may have to download the image first ([planned restarts](managed-dbaas.md#planned-restarts)). A database on the platform's
   backup store, or without backups, takes the provider's chart, and from three instances on chart 0.6.2 also brings
   synchronous replication to one replica, which gives way while none is there. **With several instances it takes the chart only when
   the chart brings no new PostgreSQL parameter**, because CloudNativePG refuses a new image and new parameters in one
   change: charts 0.6.3 and 0.6.4 set the [keepalive](managed-dbaas.md#silent-connections) and the
   [limit of the log](managed-dbaas.md#when-the-disk-is-full). The upgrade of a managed-services platform writes them on every
   `Cluster` it finds, and then nothing is new. Otherwise a database on chart 0.6.0 or later keeps its chart and
   takes the image alone, and one on an older chart is refused: `bump-chart` first.
4. **The page says "The system image is being updated" until every instance has left the old image** and the primary has the
   new one. Let a running migration end before you start, and do not create tables, indexes or logical databases until then:
   what is committed after the look is not looked at. An hour after the look a primary that is away no longer counts as an
   update, unless its image cannot be pulled.
5. With pgvector run `ALTER EXTENSION vector UPDATE` afterwards. If columns without an index use an ICU or glibc collation,
   PostgreSQL warns about its version: run the `ALTER COLLATION` lines of [step 4 below](#update-in-place-with-a-reindex-the-operator)
   and `ANALYZE`. Refresh a materialized view that selects rows by such an order or converts times with a time zone.
   The update also brings a newer minor release of PostgreSQL, whose
   [release notes](https://www.postgresql.org/docs/release/) ask for a `REINDEX` of every GiST index with `gist_trgm_ops`
   (pg_trgm) and every btree index on a `bpchar` column declared without a length. Those could be damaged before the update already.

Take a backup first and wait until it is complete. The update is refused (`409`, nothing changed) also when:

- ProxCloud cannot connect to port 5432 of the writer's load balancer. The operator should check the route and the
  portal's source address under **Platform setup → Network → Platform addresses** for this location. Wait for the
  next services sync and retry. The customer does not need to edit **Allowed CIDRs**. If the connection succeeds
  but the check fails, the API log has the cause (`the check of the text order failed`), without credentials;
- a logical database takes no connections (`ALLOW_CONNECTIONS false`);
- the database is not ready: it is restored, scaled, restarted or upgraded, or an instance is away. This is asked of
  ArgoCD and of the database's `Cluster`, before the look and after it;
- **its disk is full**: grow the storage first ([how](managed-dbaas.md#when-the-disk-is-full));
- an earlier change is not applied yet, or the database was changed during the look;
- a backup younger than a day is not complete. A scheduled one that starts right after that can still fail in the restart; the
  next one runs as planned;
- the database is on a chart before 0.6.0 and cannot take the provider's in the same change (step 3), because it backs up to a
  store the operator configured, or has several instances and the chart brings new parameters: `bump-chart` first
  ([before chart 0.5.1](managed-dbaas.md#silent-connections) set the parameters by hand before that).

While the new image has not reached the cluster, a larger disk, more instances and turning backups on wait too
([holds](managed-dbaas.md#actions-a-database-does-not-take-now)). MariaDB and the other engines do not have this action (`400`).

**What the look does not see:** what your application sends, what the rows hold, and your functions, views, defaults, triggers
and policies. Search those for [old names of time zones and old ciphers](#time-zones-ciphers-and-rounding) first: they fail after
the update, or give another time without an error.

**A restore without a time soon after the update** replays the archive to its end, which can lie some minutes back. When
that is before the drop of an index in step 2, the copy has the index on Debian 13: drop it there and create it again.
A restore to a point between a drop and a rebuild can lack that index. Recreate it on the copy.

**When the new image cannot be pulled**, a database of one instance is away and one of several keeps its old primary. The
page goes on saying that the update runs. Make the image available and the update goes on by itself. **While no instance has
started on the new image**, the operator can go back instead; the first line undoes the change, the second ends the sync that waits for the pod, because ArgoCD reads no newer values before that:

```sh
kubectl -n argocd patch application <database id> --type merge \
  -p '{"metadata":{"annotations":{"proxcloud.io/os-base-since":null}},"spec":{"source":{"helm":{"valuesObject":{"postgresql":{"osBase":null}}}}}}'
kubectl -n argocd patch application <database id> --type json \
  -p '[{"op":"test","path":"/status/operationState/phase","value":"Running"},{"op":"replace","path":"/status/operationState/phase","value":"Terminating"}]'
```

**FerretDB is not affected.** Its CloudNativePG backend has one matched pair of images for each version and does not read
`osBase`.

#### What passes and what is refused

The look has lists of what is proven, not of what is known to break, because a miss gives wrong answers without an error. The
price is that harmless things are flagged too, among them every function of your own. The right column cannot be carried
across unchanged. When the only use is in an eligible index, the dialog offers to rebuild that index instead.

| Passes | Refused, with the reason in the answer |
|---|---|
| Keys on numbers, text in collation `C`, uuid, dates, enums, arrays, `jsonb`, `inet`, your composite types, domains and ranges of these | A collation of glibc or ICU, also inside a type; an operator class, operator or base type of your own |
| `lower(email)`, `md5`, `encode(sha256(…), 'hex')`, `regexp_replace`, `coalesce`, `CASE`, `IN`, `LIKE`, `~`; soft delete (`WHERE deleted_at IS NULL`) | **A function of your own**, also a wrapper such as an `IMMUTABLE` one around `unaccent()`; `digest()` of pgcrypto |
| `date_trunc('day', ts)` on `timestamp`, `ts::date`, `extract`; on `timestamptz` with `AT TIME ZONE 'UTC'` or an interval | Any other zone, also `'Etc/UTC'`, and `date_trunc('day', tz, 'UTC')`; `age` of two `timestamptz` |
| In a `CHECK` also what PostgreSQL works out anew each time: `now()`, `CURRENT_DATE`, `tz::date`, a date compared with a `timestamptz` | |
| `+ - * /`, `round`, `abs`, `mod` | `sqrt`, `^`, `exp`, `ln`, `sin`, `atan2` and the other functions of `libm` |
| `jsonb` with `gin`, also `jsonb_path_ops`; `data->>'email'`, `(data->>'n')::int`, `jsonb_path_query_first` | `xpath` and the rest of XML (`libxml2`) |
| Text search with the built-in configurations, or your own from `simple`, the stemmers and `unaccent` | A configuration with a synonym, thesaurus or ispell dictionary, or a template of your own |
| pg_trgm, citext, hstore, btree_gin, btree_gist (`EXCLUDE (room WITH =, during WITH &&)`), unaccent | ltree, intarray, cube, earthdistance (`ll_to_earth`, a column of type `earth`) and other extensions, where something stored uses them |
| pgvector: HNSW and IVFFlat with every distance, `vec::halfvec(…)`, `binary_quantize` | A distance or `vector_norm` in an expression |

The images have no PostGIS. A form such as `(a, b) < (1, 2)` is refused as an `expression` with its internal name. The look
trusts what PostgreSQL and these extensions ship: a superuser who has changed one of their own objects must copy.

Tried on 2026-12-24 with 15 to 18 (amd64; arm64 was not tried): more than 70 indexes and constraints of the left column over
18,000 rows, made on Debian 11 and opened on Debian 13, were valid (`amcheck`) and gave the answers of the table.

### Copy into a new database

For PostgreSQL 14, and for what the update in place refuses. Works across Debian releases and major versions, needs no
operator, and builds every index anew. The new database runs Debian 13, so change old names of time zones and encrypt
values of old ciphers again first ([list](#time-zones-ciphers-and-rounding)). Create the new database, stop the writers, then for each logical database:

```sh
pg_dump --format=custom --no-owner --load-via-partition-root "$OLD_URI" | pg_restore --no-owner --exit-on-error --dbname "$NEW_URI"
```

Without `--load-via-partition-root` a row that now belongs to another partition ends the copy with an error. With it the row goes
where it belongs, and a partition for it must exist. Use the `pg_dump` of the newer major. Create users and logical databases
on the new one first (**Databases & users** tab). Check the data, switch the application to the new endpoint, and delete the
old database when you no longer need its backups.

### Update in place with a REINDEX (the operator)

For a database that the update in place refuses and that is too large to copy. It restarts the database, and nothing in it
can be trusted until step 4 is done.

**Not for a database where the answer names a partitioned table** (range, list or hash) or a type that a column uses: rows can
now belong to another partition, and no `REINDEX` moves them. [Copy](#copy-into-a-new-database) such a database. The answer
names 20 objects at most; [the query](../internal/cloud/dbaas/systemimage_objects.sql) without its `LIMIT` names all.

1. Take a backup and wait until it is complete. Stop the writers and readers of the database.
2. Pin the provider to chart 0.6.0 or later and `bump-chart` the database.
3. On the database cluster, set the base and wait until the Cluster is healthy on the new image. The annotation is the time at
   which the writers were stopped: a restore to a time before it opens on the old image.

   ```sh
   kubectl -n argocd patch application <database id> --type merge \
     -p '{"metadata":{"annotations":{"proxcloud.io/os-base-since":"2026-12-24T10:00:00Z"}},"spec":{"source":{"helm":{"valuesObject":{"postgresql":{"osBase":"trixie"}}}}}}'
   ```

4. In **every** logical database, as `postgres`:

   ```sql
   REINDEX DATABASE;
   ALTER DATABASE <name> REFRESH COLLATION VERSION;  -- 15 and later; not needed for a database with collation C
   SELECT format('ALTER COLLATION %I.%I REFRESH VERSION;', collnamespace::regnamespace, collname)
     FROM pg_collation WHERE collversion <> pg_collation_actual_version(oid);  -- run what it prints
   ALTER EXTENSION vector UPDATE;                    -- if installed
   ```

   Then make again what the answer named and `REINDEX` does not repair:

   - each `CHECK`, or the planner can leave out rows that are there: `ALTER TABLE … DROP CONSTRAINT c, ADD CONSTRAINT c CHECK (…)`,
     and the same with `ALTER DOMAIN`. It fails where a row no longer fits: correct the row. `VALIDATE CONSTRAINT` does not look again;
   - each stored generated column: drop it and add it again;
   - each table with a row filter in a publication: empty it at its subscribers and copy it again.

   Change old names of time zones and old ciphers ([list](#time-zones-ciphers-and-rounding)) before step 1. `REINDEX DATABASE`
   without a name needs PostgreSQL 16; before that, name the database.
5. Start the application again and take a new backup. A restore to a time between the annotation and the end of step 4 opens
   on Debian 13 and needs step 4 again. So does every restore to a time before the move when the annotation is missing.

## The portal's own database

The `proxcloud` chart runs the portal's database on `18.7-standard-trixie` (before: `18.6`). Unlike a customer's
database it moves with the chart upgrade, with one restart. The chart sets no locale, so CloudNativePG makes the portal
and Keycloak databases with collation `C`, whose order no Debian release changes; a test keeps it that way. Two cases
need a hand, with `cnpg.imageName: ghcr.io/cloudnative-pg/postgresql:18.6` to keep the old image until then:

- you made a database, column or index in that Cluster with another collation: do step 4 of [the REINDEX](#update-in-place-with-a-reindex-the-operator) after the move;
- you added CloudNativePG's in-core `barmanObjectStore` backup to that Cluster: the new image has no Barman Cloud
  binaries, so change to the barman-cloud plugin first.

## Update the images

1. Take the new `<minor>-standard-trixie` tag of each major and its index digest from the registry, and change the
   `trixie` map in `_helpers.tpl` and `cnpg.imageName` in the `proxcloud` chart. Compare the package lists.
2. Never change the map without `osBase`, and never point a base at another Debian release: a new release gets its own
   key, and `PostgresOSBase` in [`engines.go`](../internal/cloud/dbaas/engines.go) selects it for new databases.
3. Bump the chart version, and move the tests
   ([`postgresql_patch_test.go`](../internal/cloud/dbaas/postgresql_patch_test.go),
   [`test_postgresql_catalog.py`](../installer/tests/test_postgresql_catalog.py)). The BOM and the providers take the new
   chart after it is published.

## Tried on test sites

On 2026-12-24, with a portal built from this change, on two sites of three nested Proxmox nodes and with writes going on. The
databases were on PostgreSQL 18.6 for Debian 11 and are on 18.7 for Debian 13 since.

| Database | New writes failed for |
|---|---|
| One instance | 32 and 51 seconds |
| Three instances | 10 and 18 seconds |

- 30,566 acknowledged records of one site and 37,367 of the other, in PostgreSQL, S3 and the Kubernetes APIs, were compared
  afterwards. None was missing or changed.
- One of the databases was on chart 0.5.3 before: chart and image changed in one step, to chart 0.6.2.
- The page showed that the update runs, and stopped saying so once the primary was on the new image.
- A restore to a time before the update opened on the old image with the notice and the button. A restore of the newest state
  opened on the new one. The first had fewer rows than the second, as it should.

## Not proven yet

An update that brings chart 0.6.3 or later, whose parameters must be on the `Cluster` already: the tests compare the chart's
parameters with the portal's rule, and no cluster ran it. A failed pull and the way back, and WAL archiving from the `standard` image over days. The tests render the chart, drive the
portal's code and run the look over TLS against 15 to 18; majors 15 to 17 moved in containers only.
