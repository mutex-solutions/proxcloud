### Added

- Managed Vault: `POST /api/v1/admin/platform/installations/{id}/vault/continue` takes a prepared installation to a running voter. It creates the keys and Secrets, starts the voter, checks its disk and its login, removes the first-start file and restarts it once. Each call goes as far as it can and says what it waits for; the same call again resumes without a second disk or new keys.
- Managed Vault also checks that a system machine has the CPU and memory for the voter. `vault/continue` checks the placement and the disk space again before it makes any key, and that the cluster admits the voter's pod.
