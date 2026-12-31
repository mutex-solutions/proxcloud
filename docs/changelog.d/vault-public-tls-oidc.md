### Added

- Operators can prepare a publicly trusted Vault certificate by upload or Cloudflare DNS-01. Edge enrollment puts it on the public edge when `publicCertificateSecret` names the prepared Secret. Check warns 30 days before expiry; a renewed certificate needs a new enrollment.
- Helm and Compose can provision a confidential `proxcloud-vault` client with exact browser and CLI callbacks in the customer realm. `docs/managed-vault-public-tls.md` includes the external Keycloak template and an offline sign-in check.
