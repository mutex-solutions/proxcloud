## 2026-12-04: PR #682 SSO guard accepts the operator's realm-level providers (trust boundary, no new element)

**What changed**
- Trust boundary "Operator's realm-level IdP to customer realm": new row in c2-containers.md. A session whose `idp`
  claim names a provider the operator added to the customer realm for everybody is accepted next to organization
  providers and judged like a password session: enforced SSO applies, an account bound to an organization's provider
  stays closed to it, first sign-in binds nothing and joins nothing.
- Per-org SSO component (`internal/platform/sso/guard.go`): behaviour change. `Guard` asks the realm about an alias
  that is no organization's (`realmProvider`: `GET identity-provider/instances/{alias}` through the existing Keycloak
  Admin API client and service account, one answer kept a minute, three seconds at most; an answer counts as "on" only
  when it names the alias asked about). It is the guard's first
  call to Keycloak on the request path; the relation API to Keycloak Admin API already existed. Turned off or
  deleted in Keycloak, or no answer: refused.
- `internal/platform/user/user.go`: `users.ssoAlias` holds only an alias in the product's `org-` namespace
  (`OrgIdPPrefix`, `OrgAlias`); a stored alias of another kind reads as no binding.

**Why**
- The self-hosting guide promises social sign-in for everybody as realm configuration. The guard accepted such an
  alias only while no organization had a provider: on a site with one organization provider, people signed in through
  Google or Microsoft got "Your organization's single sign-on is turned off" on every request. The realm is asked,
  and no list is configured, so an operator does nothing after adding a provider; the `org-` namespace is excluded so
  that an organization's provider a replica does not know yet never escapes the verified-domain rule.

**Diagrams updated:** none (c2-containers.md trust-boundary table, c3-components.md Per-org SSO row, c4-code.md
sequence (d) note).
