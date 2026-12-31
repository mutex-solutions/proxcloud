### Fixed

- A PostgreSQL option that does not come up, for example because a machine cannot get the image of a package, can be switched off again with `SET_POSTGRESQL_OPTIONS` while the database is not ready and without a backup. The portal then replaces the instance that cannot start, and its volume stays. An option that a logical database uses is still not removed.
- MariaDB startup plugins that were never verified on all instances can be taken out with `SET_MARIADB_PLUGINS`. `data.database.mariadb_plugins.status` is `FAILED` when an instance cannot start or the change was refused.
- `GET_INDEX_DEFINITIONS` also returns the indexes that were dropped for a system image update and still wait for the new image. The saved definitions are deleted once an index is back or left out, and with the database.
