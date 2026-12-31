### Added

- Managed Vault: `vault/continue` now also enrolls the running voter and ends in the phase `awaiting_custody`. It stores the portal's Vault login, makes the backup bucket with one write and one read user in the internal object store, and writes the first record of the revocation journal. It waits for the operator's continuity storage and names the IDs that the `vault-continuity` program needs. An interrupted call resumes with the same logins and keys.
