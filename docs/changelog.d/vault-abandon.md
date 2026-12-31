### Added

- Managed Vault: `POST /api/v1/admin/platform/installations/{id}/vault/abandon` takes back an onboarding that was never published, from any phase. Until now one lost answer during the preparation blocked every settings change, Apply and Remove of the installation for good. It deletes the Vault with its disk, stops at any object that the onboarding did not make, and refuses once a provider, a project binding or a recovery exists. The same call again resumes.
