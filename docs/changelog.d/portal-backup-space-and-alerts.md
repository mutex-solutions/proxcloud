### Fixed

- Portal database backups in the installer's `cnpg-backups` bucket no longer grow without limit: stage 45 (`make install`, not `make upgrade`) makes a key that reads and writes only below the folder `portal/` (`cnpg-backups-portal`, secret in `generated/rustfs-portal-secret`) and, on a bucket without lifecycle rules, a rule that frees deleted files after their Object Lock.
- The installer now refuses portal backup values that the chart refuses (schedule, retention, plain HTTP endpoint, CA without HTTPS, alert settings) before it changes anything, and waits for the `ObjectStore` and `ScheduledBackup`.
- The optional backup alerts include `ProxCloudPortalWalArchiveBehind`: WAL that cannot be archived fills the database volume. The runbook says how to recover.
