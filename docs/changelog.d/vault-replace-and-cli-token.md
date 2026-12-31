### Added

- Vault administrators can replace the credential of an application login that has a SecretID in the console or with `POST /project/{id}/vault/approles/{loginId}/replace`. The old credential and its sessions stop after a chosen overlap of 0 to 24 hours, never later than their own expiry. The pair uses one of the 20 logins, and the list shows the deadline and the last use.
- `POST /project/{id}/vault/token` gives a signed-in person one short token for the Vault command line: at most one hour, never longer than the access token of the request, read-only unless write is asked for and allowed, and revocable as a native session. A person can have five open tokens per Vault.
