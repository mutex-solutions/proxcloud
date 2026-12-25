### Upgrade notes

- **The internal store of a managed-services platform gets its room back.** Within about 15 minutes of the upgrade the store
  starts to remove what the retention of the database backups has deleted since v0.16. No backup that is listed goes, and no
  part of the log that goes with it. Nothing to set: it is a maintenance job, so it runs with the job scheduler off too. If you
  want to keep a deleted file, copy it before the upgrade ([details](docs/managed-dbaas.md#when-backup-files-leave-the-store)).
- **The backups of a database that is deleted from now on go too**, after as many days as the database kept them, and about two
  more. Before, they stayed for good. This holds for the databases of a deleted project as well. Customers could not restore
  them, but an operator could have used the files.
- **The files of a database that was deleted before the upgrade stay.** The portal has no record of it. The same page says how to
  find and remove them.
- **On a store of your own nothing changes.** If its bucket is versioned, as the one that the installer makes is, deleted backups stay
  in it until you set a rule. The page has one to copy.
- **With the job scheduler off, deleted databases are now cleaned up after as well**: within about 15 minutes of the upgrade the
  secrets of databases that are gone, and the namespaces they leave empty, leave the database cluster. Until now this was part of the
  services sync, which needs the scheduler. A MariaDB database that is gone without a delete keeps its volumes and secrets.
- With MariaDB on sale, plan 9 times the data of its databases in the internal store, not 8, and 27 times instead of 24 if each
  gets three backups a day.

### Fixed

- **Database backups that expired leave the platform's store.** Each project's bucket there is versioned, and the backup tools
  of PostgreSQL and MariaDB delete a file without its version, which only hides it. So the store filled up, whatever retention was
  set, and a full store stops the log archive of every PostgreSQL database. The portal now gives every such bucket a rule: deleted
  and replaced files stay for one to two days, as a safety net, and then go. A rule that you set on a bucket yourself, before the upgrade or after it, is kept word for
  word, and the portal's own rule leaves the files alone that yours is for.
- **A database that is deleted while the periodic cleanup runs is cleaned up after as one that was deleted.** The cleanup could take
  it for one that was lost, and forget the delete.
