## 2026-12-31: Guests of other Microsoft tenants in an organization's single sign-on

**What changed**
- Keycloak: an organization's OIDC provider with guest access whose issuer is one Microsoft Entra tenant gets five mappers. They copy `tid`, `oid`, `idp`, `email` and `xms_edov` to user attributes for administrators only, and the scope `proxcloud-sso` puts them in the access token. The API reads them into the request context.
- `sso.Service.guest`: the guard can let in a guest outside the provider's verified domains. Before the first account row it checks the claims and reads the provider, its retirement, the owner of the address's domain and, by invitation only, the organization invitation from PostgreSQL. Later requests match the stored organization, tenant, object and home tenant. The enforcement of other organizations still applies. Only `all` with automatic provisioning gives a membership without an invitation.
- `user.User.Guest`: the mark on the account, written with the provider alias in the insert that makes the row. Organization and project invitations check the original address and the organization together. No new table or index.
- `guestSession`: every other session and token of a marked account is refused while its provider does not vouch for it, also while the provider is being removed and after an older version removed it. The guard reads the mark from the account; it keeps for an hour only that an account has none.
- Removing a provider ends its guests' credentials and memberships and clears their Keycloak email verification before it releases the accounts. A guest's row, memberships (also those an operator gives) and credentials are written under the advisory lock that changes of the provider hold, and only while its alias is not retired.
- Every organization provider marks the Keycloak accounts it creates (user attribute `sso_origin`). `user.Repo` asks `sso.Service.FirstSight` before a person's first row: a marked account that comes without its provider is refused while the provider exists, and starts with an unconfirmed address when it is gone. The reconcile loop marks the accounts of older providers once.
- Organization instances use sync mode `IMPORT` instead of `FORCE`, also existing ones (`syncInstance`), and an instance that is new, made again or found disabled is turned on only once it has all its mappers. `syncInstance` turns Trust Email off in Keycloak where the database does not have it.
- The client console finds the provider from an organization invitation or the sign-in address `/sso/<alias>`, never from an email address. Managed Vault keeps the Entra claims with a console session to check it again, without the bearer token.
- The sign-in drill (`test/sso-drill`) has a fake Entra tenant and takes guests from the setting to the removal of the provider on a real Keycloak.

**Why**
- A guest's provider vouches for the address in one organization only, so the address must never count as confirmed elsewhere. The claims travel the way `idp_groups` does: no call to Microsoft and no stored provider token.
- Keycloak's verification flag does not say who vouched for an address, and with `FORCE` a provider could give an existing account somebody else's address, confirmed by Trust Email.

**Diagrams updated:** the sign-in sequence in `c4-code.md`; the Per-org SSO row in `c3-components.md`.
