### Added

- Operators can mount the qualified PostGIS core and pg_cron packages on a PostgreSQL 18 database, by image digest, with `postgresql.extensions` in database chart `0.8.0`. pg_cron runs the jobs of one chosen database, at most five at once. Other changes of the database keep the packages, and the portal refuses a chart or PostgreSQL version that cannot start them.
- A restored PostgreSQL database gets the query statistics, pgAudit and packages that its source had at the restored time. Its pg_cron jobs stay paused until the operator resumes them. When it is not known what the source had, or the location cannot start it, nothing is created.
