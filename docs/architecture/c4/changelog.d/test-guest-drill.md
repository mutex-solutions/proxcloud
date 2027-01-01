## 2026-12-31: The sign-in drill covers guests of other Microsoft tenants

**What changed:** The sign-in drill (`test/sso-drill`) has a fake identity provider in the form of a Microsoft Entra tenant and a scenario that takes guests from the setting through the first sign-in, the invitation and the binding to the removal of the provider, on a real Keycloak.

A guest's first account row, memberships and credentials are now written under the advisory lock that changes of the provider hold, and only while the provider's alias is not retired. A request that the guard let in as a guest's is refused when the account was released meanwhile. The guard knows the tenants of all configured Entra providers, including one whose removal is running.

Every organization provider marks the Keycloak accounts it creates (user attribute `sso_origin`, written by a mapper of the provider). `user.Repo` asks `sso.Service.FirstSight` before it writes a person's first row: a marked account that comes without its provider is refused while the provider exists, and starts with an unconfirmed address when it is gone. The reconcile loop marks the accounts of older providers once. An instance that is new, made again or found disabled is turned on only once it has all its mappers, by a save as well as by the reconcile loop.

Organization instances use sync mode `IMPORT` instead of `FORCE`, also existing ones (`syncInstance`): a provider sets the address and name of an account when it creates it and never again. The mappers for groups and Entra claims keep their own `FORCE`. `syncInstance` also turns Trust Email off in Keycloak where the database does not have it, and the reconcile loop then sets the mapper of the mark back for new accounts, so that the mark of an account always says what the provider vouched for.

**Why:** The claims pass through Keycloak's mappers, user attributes and token scope before the guard sees them. Only a real Keycloak shows that path. A request that had passed its checks could write a row, a membership or a token after the removal had cleared the guest's binding. And Keycloak's verification flag does not say who vouched for an address: one that only an organization's provider had vouched for could count as confirmed. With `FORCE` a provider could also give an existing account somebody else's address, confirmed by Trust Email.

**Diagrams updated:** the sign-in sequence in `c4-code.md`; the Per-org SSO row in `c3-components.md` names the guest rules.
