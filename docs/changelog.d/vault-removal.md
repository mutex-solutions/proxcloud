### Added

- **Remove a Managed Vault.** Vault administrators who can also manage cloud resources can remove a project's Vault from a location, in the console or with `POST /project/{id}/vault/remove`. They confirm the project name and the number of secrets and keys. All logins and sessions end at once. A last backup is taken if the Vault held data, then the namespace is deleted. An interrupted removal goes on by itself. Enabling the Vault again starts with a new, empty namespace. A Vault whose setup did not finish, or whose location the operator has switched off, can be removed too. A Vault that was never enabled can be detached from the project.
- **Delete a project that has a Managed Vault.** Until now this was refused. The console names the secrets and keys that are lost and asks once more; API requests confirm them with `vaultSecretCount` and `vaultKeyCount`. The data is kept during the grace period. Cancelling the deletion keeps the data but not the old logins.

### Fixed

- After a project moved to another organization, the new organization could not open the project's Managed Vault. The Vault now moves with the project. The data stays, all sessions end and application logins have to be issued again.
