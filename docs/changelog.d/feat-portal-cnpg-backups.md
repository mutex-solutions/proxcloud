### Added

- Optional S3 base backups and continuous WAL archiving for the portal's CloudNativePG database, with an immediate first backup, retention and support for a private S3 CA. The chart refuses a plain HTTP endpoint unless `cnpg.backup.s3.allowInsecureEndpoint` is set. The runbook restores into a separate cluster and checks the data with SQL; it does not cover moving the portal to the restored database.
