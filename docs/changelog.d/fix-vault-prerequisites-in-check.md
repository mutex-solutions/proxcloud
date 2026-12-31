### Fixed

- Managed Vault: once the release has Vault, **Check** has a row `vault-site` that names what is missing: the organization SSO guard (without it every Vault request of a customer answers 503, also on a site with only application logins), a platform release with Vault, or an internal object store in mode `standalone`. It never fails a check, and warns only a site that has Vault.
- `vault/prepare` on a site with a distributed object store now says that Vault needs a `standalone` store, instead of only that the preparation was not confirmed.
