### Added

- Managed Vault: an operator can restore a verified snapshot on a new disk with `GET` and `POST /api/v1/admin/platform/installations/{id}/vault/recovery` and `POST .../vault/recovery/continue`. The portal closes Vault, stops the old voter, keeps its disk, starts an empty voter on the next disk and sends the snapshot once. Vault stays closed after it: the step that opens it again is not part of this change.
- `vault-continuity -replace-recovery-case` allows a new restore on another disk after the one attempt of a recovery case was used.
- The portal records the newest version of each Vault secret and Transit key, so that versions lost in a restore can be reported.
