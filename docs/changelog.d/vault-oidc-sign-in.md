### Added

- Managed Vault: people can sign in to the native endpoint with `bao login -method=oidc`, once the operator has connected the sign-in client. The token lasts at most one hour and reads; `role=writer` asks for one that also writes. The sign-in rules of organization SSO and the current rights are checked at the sign-in and at every request, each session is in the audit log, and administrators can revoke it. After the update, renew the native edge: it has two new routes.
