### Fixed
- **The audit log names the caller's address for changes made through MCP tools.** They were recorded with `127.0.0.1`. The
  address also comes from the proxy when it adds `X-Forwarded-For` as a header line of its own.
- **The audit log says what was changed in more places.** A batch go-live lists its migrations with the answer to each, and the resource type of migration events is now `PVE_MIGRATION` (was `MIGRATIONS`). An
  account credit made or deleted through the Admin API names its billing profile, amount and currency. A dry run of the
  move to the CSI gateway or of enabling block volumes is marked `dryRun`.
- **A failed preparation, publication or attachment of Vault is always in the audit log**, also when the operator closed the page
  or the time ran out before the answer.
- **Refused storage calls of a cluster no longer fill the audit log.** Up to ten a minute are recorded for each cluster and API
  replica, and a later event says how many were left out.
- **The financial figures of a billing profile in the operator console are never a false 0.** When one cannot be read, the
  request now answers an error.
- **Single sign-on domains: the limits also hold for requests at the same time.** An organization cannot claim more than 20
  domains, and one that requires single sign-on keeps at least one verified domain.
