### Added

- The administrators of a project get a mail 14 days and 1 day before a Managed Vault application login expires, once the portal has a mail server. The mail names the project, the login and its expiry, never the secret path or a credential. A login that was revoked or replaced, or whose project was transferred, gets none. The text is the message template `vault_login_expiry`. For this, the check on the mail outbox table changes: an API of an older release does not start on it.
