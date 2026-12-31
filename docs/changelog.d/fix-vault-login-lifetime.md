### Fixed

- **Managed Vault: an application login lives as many days as you chose.** A login with a SecretID stopped after 32 days, also when 90 days (the default) or up to 365 were asked for. Only the shown expiry told it. If Vault still cuts the time, no login is given out, and the log of the portal says why.
  - Logins that were issued before keep their 32 days: compare the expiry in the list and replace them.
  - In a project that already had an application login, new ones for more than 32 days are refused until its Vault runs chart 0.5.1 or later.
  - Logins for a Kubernetes service account were never cut.
- Managed Vault: a new application login no longer fails when the clock of the Vault server is ahead of the portal's.
