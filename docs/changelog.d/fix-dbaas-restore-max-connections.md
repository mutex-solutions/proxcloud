### Upgrade notes

- **A restored PostgreSQL database has the source's `max_connections`** instead of the default of 100 (#1274). Databases
  restored before keep what they have. A restore that already hangs does not recover by itself: delete the new database
  and restore again.

### Fixed

- **A PostgreSQL restore finishes after `max_connections` of the source was raised** (#1274,
  `internal/cloud/dbaas/service.go`, `internal/cloud/dbaas/values.go`). A restore to the latest state, or to any time
  after the raise, stayed in progress for good when no base backup had been taken since: PostgreSQL pauses its recovery
  when the archive asks for more connections than the new database allows, and the new database had the default. It now
  gets the source's current value. A value that was raised and lowered again since the base backup, or that is raised
  while the restore runs, still stops it; `docs/managed-dbaas.md` says what to do.
