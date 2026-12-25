## 2026-12-26: the portal sets lifecycle rules on the backup buckets of the internal store

**What changed**
- Component "DBaaS" (`dbaas/backup_expiry.go`, `client/objectstore_rustfs_expiry.go`): the new maintenance job `backupExpiry` lists
  the buckets of the platform's internal store at its admin address, with the root key, and gives every project's backup bucket a rule
  that ends old versions after a day and one for the delete markers. It reads and writes the rules as text, because the S3
  client drops what RustFS knows beyond S3, and rules set by hand must stay as they are. Where its own rule for old versions
  belongs follows from those alone at every run, so it does not matter who was there first: of two rules the shorter wins.
- The orphan sweep of deleted databases (`syncjob.SweepDatabases`) moved from the services sync to a maintenance job of its own,
  `databaseSweep`. It adds a rule for the folder of a deleted database, with the day its retention is over. The marker
  Secret notes that retention at the delete, is read again once the Application is gone, and is deleted only at the revision that was read.
- S3 has no single step for reading and changing the rules, so every writer holds an advisory lock for the bucket
  (`dbaascred.Repo.ExpireBackups`). Making a project's backup user sets no rule and does not wait for that lock.

**Why**
- The buckets are versioned and the backup tools delete without naming a version, so no backup that expired ever left the
  store. The store's own rules need no job that remembers a date, and a rule that was set twice does no harm.
- The job scheduler is off after an install, because it also charges. The upkeep of the store may not depend on it.

**Diagrams updated:** none; `c2-containers.md` (row "Scheduler and durable workers"), `c3-components.md` (row "DBaaS")
