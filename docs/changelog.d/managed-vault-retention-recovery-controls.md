### Added

- Managed Vault selects a one- to seven-day backup window and expires recorded versions and abandoned uploads without touching the last verified copy or the recovery journal.
- Isolated recovery checks a known KV version and decrypts a ciphertext captured before the snapshot. A mismatch leaves the region closed.
- A restored Vault gets new service logins before its checks, and the ones from the snapshot stop working.
