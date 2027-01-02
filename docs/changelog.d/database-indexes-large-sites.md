### Fixed

- **Large sites stay fast.** One search in an organization's audit log read the events of all organizations, and with many
  sessions these searches used up the CPU of PostgreSQL. Each organization, account and project now reads its own events
  only. Lists of resources, each sync and each charge find their rows by index too. Measured on PostgreSQL 17 with 4 CPUs
  and 3 million audit events: an organization without events waited 1.3 s for its log and now waits less than 1 ms; the
  open bill among 25,000 took 0.8 s and now takes 2 ms.
- **At the first start after the upgrade** the portal builds eight indexes in the background, after it answers. It stays in
  use and the previous version can run beside it. 3 million audit events (2.6 GB) took 38 seconds with the database in
  memory, longer on a slow disk, and need 0.7 GB more disk; 25,000 bills took a second. The log says `building a database
  index` and `database index built`. A build that breaks off is repaired by itself. An index of yours that has the same
  name is not touched: the log names it. A long transaction, for example a running `pg_dump`, makes a build wait. Three
  small indexes on `cloudResource` are built with the start: 0.1 to 0.2 s each for 12,000 resources.
- **Finished charges leave the job queue after 24 hours.** Nothing deleted them before: 1,000 billing profiles charged
  each minute left 0.9 GB a day. The new maintenance job `jobCleanup` runs every five minutes, and its first runs delete the
  old ones. PostgreSQL reuses the space, the files do not shrink. The receipts of the charges stay. Taking the next job no
  longer gets slower with the number of finished ones.

### Changed

- A search in the audit log of an organization or an account ends after 10 seconds with `422` and asks for a shorter
  period. `from` and `to` now limit what is read.
