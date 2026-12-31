## 2026-12-31: a MySQL database admits its own backup jobs

**What changed:** The network policy of a MySQL database with backups admits the pods labelled `proxcloud.io/backup-of: <database id>` to port 6450, the backup sidecar of its instances. The database chart puts that label on the operator's backup jobs through the storage definition.

**Why:** The operator names a job's instance after the backup, not the database, so the default deny of the namespace dropped its call and every backup failed.

**Diagrams updated:** none; the operator's backup jobs already ran in the project's database namespace.
