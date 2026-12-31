### Added

- Managed Vault: the portal can now make the certificates, logins and first-start file of a new installation. It makes them once per onboarding and stores them encrypted. Nothing uses them yet: Managed Vault stays off.
- `proxcloud-vault` chart 0.4.0: `dataSlot` lets a restore use a new disk while the old disk is kept, and the private edge allows two read-only requests for the Raft members.

### Fixed

- `proxcloud-vault` chart: OpenBao 2.7.4 did not start with the rendered audit setting, and a snapshot restore failed because the server had no place for its temporary file.
- Managed Vault: OpenBao refused every secret and key request of a project, because the short-lived project tokens were children of the portal's own token.
