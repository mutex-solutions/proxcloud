### Fixed

- **Managed Vault: an application login that has reached its end can be revoked.** Vault forgets the SecretID of an expired login, and the portal then failed on every attempt to clean up. The login stayed blocked, kept its name and counted toward the limit of 20. Logins that are stuck this way are now revoked by the regular maintenance.
- Managed Vault: a Transit key name must start and end with a letter, a digit or `_`. Vault has no place for a name such as `orders-`: the creation failed, and the name used one of the ten keys of the project for good. Places that were lost this way are now released by the regular maintenance.
