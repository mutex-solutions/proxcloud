## 2026-12-31: Account checks for sessions and operator grants

- Redeeming a promotion code and personal Vault sessions check the account before relying on its memberships.
- Sandbox keys owned by people use the same organization sign-in guard as member registry tokens.
- User deletion removes the local grant only when there is no operator issuer. A grant that waited for the deletion is refused, and the operator gate refuses a deleted account.
- The address shown on an operator grant for an account ID is no grant to that address. Another account with the address and no grant gets a row of its own with the role `REVOKED`. A sign-in writes the list under the role assignment lock.
- `users.emailClaimAt` keeps the issue time of the newest token. Email claims apply in that order, on the locked row. The organization and invitation routes apply the claims of the request first (`user.RequireCurrent`).
- The sign-in guard exempts an operator client only by its name. A credential without a client is never one.
