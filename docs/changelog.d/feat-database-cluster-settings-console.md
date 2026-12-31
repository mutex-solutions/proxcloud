### Added

- Change the cluster settings of a running PostgreSQL 18 database in the console. **Cluster settings** on the **Extensions** tab switches query statistics, pgAudit, PostGIS and `pg_cron` in one confirmed rolling restart, chooses the scheduler database, and pauses or resumes its jobs. It shows what is applied on all instances and what is still pending, failed, paused or unavailable.
- MariaDB databases have a **Plugins** tab where the location offers startup plugins. It changes the whole set for all instances and shows how many instances are verified.
- What is on and no longer offered by the location can still be switched off, and the jobs of `pg_cron` can be paused or resumed while the database is not ready.
