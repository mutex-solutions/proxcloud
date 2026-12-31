### Added

- **The installer can set every portal setting of the guides.** `proxcloud.portal_values` takes the chart's `api.extraEnv`, `api.extraVolumes`, `api.extraVolumeMounts`, `api.vaultNative` and `keycloakConfigCli.vault`, so GitHub builds and runners, physical servers, the Vault listener and sign-in, Vault metering and S3 period posting work on an installer site too. `proxcloud.vault_continuity` gives Managed Vault its independent disk and `proxcloud.customer_iso.staging_claim` gives customer ISO imports their staging volume. Preflight checks all of them and refuses a secret in clear text ([guide](docs/install.md#more-portal-settings)).
- **Docker Compose:** `compose.iso-staging.yaml` turns on customer ISO imports and browser uploads, and `compose.metal.yaml` turns on physical servers. `VAULT_METERING_ENABLED` and `S3_PERIOD_POSTING_ENABLED` in `.env` turn on the charges for Managed Vault and the posting of approved S3 periods.
- **Managed Vault pricing** in the admin console says when this portal records no Vault usage, because a rate then charges nothing. `GET /api/v1/admin/platform/installations/{id}/vault` has the same as `metering`.

### Changed

- **The API does not start when one of five switches is neither `true` nor `false`** and names it: `PROXCLOUD_VAULT_METERING_ENABLED`, `PROXCLOUD_S3_PERIOD_POSTING_ENABLED`, `PROXCLOUD_UPLOAD_RESUMABLE`, `PROXCLOUD_GITHUB_BUILD_EXECUTOR` and `PROXCLOUD_GITHUB_RUNNER_CONTROLLER`. A value such as `TRUE` or `1` was silently off before: correct it before you upgrade. When Vault metering or S3 period posting is on but cannot run, the log names the settings it needs.
