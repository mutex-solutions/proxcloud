## 2026-12-06: PR #736 the account reads its sign-in methods from Keycloak (new relation)

**What changed**
- Account (`internal/platform/account/signin_methods.go`): new route `GET /account/sign-in-methods` that answers the
  account's identity-provider links, read through the Keycloak Admin API client (`FederatedIdentities`, the
  `federated-identity` call the foreign-user sweep already made). The links last seen are kept per account in the new
  table `accountSignInMethods`; a link not seen before is answered with its attach time and audited once
  (`SIGN_IN_METHOD`), the audit line in the same transaction as the row. `POST /user` runs the same read at sign-in.
- New relation: Account to the Keycloak Admin API client ("provider links"). No container is added or removed.

**Why**
- Keycloak's "Linked accounts" page leaves the account console, so the console is where a person sees their methods
  and is told when one is attached.

**Diagrams updated:** c3-components.md (the edge in the component diagram and the row "Account").
