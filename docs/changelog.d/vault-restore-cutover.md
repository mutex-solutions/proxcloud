### Added

- Managed Vault: `POST /api/v1/admin/platform/installations/{id}/vault/recovery/continue` now opens Vault again after a restore. The restored voter becomes the recorded one, all earlier logins and sessions end, recorded deletions are applied again, and a new snapshot is verified before Vault opens. A project opens at once only if the portal was not put back and its secrets and keys are the recorded ones; every other project stays closed in the new state `review`.
- Managed Vault: `POST .../vault/recovery/abandon` ends a recovery case without a restore while the old voter still runs.
