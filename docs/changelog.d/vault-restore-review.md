### Added

- Managed Vault: a Vault administrator can open a project's Vault again that stayed closed after a restore. The page lists the secrets and keys that are lost, changed or unknown and everybody with access, and asks for one confirmation. Unknown names stay in quarantine until an administrator releases them. API: `GET` and `POST /api/v1/project/{id}/vault/review`, `POST /api/v1/project/{id}/vault/quarantine/release`.

### Fixed

- Managed Vault: a short failure of Vault or of the portal database during `vault/recovery/continue` no longer puts a sound project into review. The step stops and is tried again.
- Managed Vault: when the recovery journal has an entry that the portal did not start itself, no project opens without a review, also if the operator said that the portal was not put back.
