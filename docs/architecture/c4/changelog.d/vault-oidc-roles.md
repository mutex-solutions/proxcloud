## 2026-12-31: Vault sign-in roles from current rights

**What changed:** The portal has a sign-in client for project Vaults. At the start of a sign-in it configures `auth/oidc` in the namespace and writes the role `reader` or `writer` with the exact subjects that `rbac.Decide` allows then. The provisioner policy and the private edge have the routes for it, and the voters' network policy opens the host and port of the customer issuer. The `proxcloud-sso` scope puts a fixed claim into the ID token.

**Why:** Only the portal can start a sign-in, so a role made at that moment is newer than any reconcile job could keep it, and there is no copy of memberships to repair. OpenBao does not show the portal which scopes were granted; the fixed claim proves that a missing `idp` means a local account.
