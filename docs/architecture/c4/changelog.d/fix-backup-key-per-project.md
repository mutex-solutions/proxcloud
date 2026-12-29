## 2026-12-29: a backup key for each project on an operator's RustFS store

**What changed**
- With `config.database.backup.adminApiUrl` the portal calls the admin API of an operator's RustFS store, the installer's
  too, and keeps one limited user for each project there (`dbaascred.Repo.EnsureShared`). The maintenance job `backupExpiry`
  writes its key into the backup Secrets of the databases (`dbaas.LimitBackupKeys`). Bucket and prefix stay.
- The policy names the folders the databases are wired to, and the source of a restore. A pass asks for them, and the teardown
  of a project removes the user (`dbaascred.Repo.Revoke`), under the lock of that project's user.
- A database provider reads long lists of its cluster like the platform does (`kamajik8s.NewPlatform`, 128 MiB instead of 8).

**Why**
- All projects share one bucket on such a store, and every database held the key of the whole bucket.

**Diagrams updated:** none. The portal already calls the admin API of this store for tenant buckets. Updated the DBaaS and
Kubernetes API client rows in `c3-components.md`.
