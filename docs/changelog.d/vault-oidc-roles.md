### Added

- Managed Vault: operators can connect the portal to the `proxcloud-vault` client with `api.vaultNative.oidcSecret` on Helm or `VAULT_OIDC_CLIENT_SECRET` on Compose, with a CA for a private issuer. The portal then prepares the sign-in of a project namespace with the people who have the right at that moment, and an Apply lets the voters reach the issuer and nothing else outside the cluster. Sign-in through the public endpoint is not open yet.

### Changed

- The `proxcloud-sso` client scope has a new mapper, `proxcloud_sso`, in the ID token. The realm job adds it. In a realm that you manage by hand, add it before you use Vault sign-in.
