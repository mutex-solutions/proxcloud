### Fixed

- Managed Vault keeps reads available during a snapshot or backup warning when the previous copy and access checks still verify. Requests waiting on a project no longer tie up the database lock pool used by backups and other services. A replacement API retries the continuity lock after a rolling update. The API image now includes `vault-continuity` for independent enrollment and recovery fencing.
