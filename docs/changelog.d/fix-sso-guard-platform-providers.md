### Upgrade notes

- **Identity providers you added to the customer realm yourself (Google, Microsoft, GitHub, …) are judged by new
  rules.** Nothing has to be configured: the API asks the realm about such an alias through the SSO service account
  (`proxcloud-idp-admin`, role `view-identity-providers`) and keeps the answer for a minute. What changes for an
  installation that already has such providers:
  - **An organization has SSO:** their sessions were refused (`sso_idp_disabled`, "Your organization's single sign-on
    is turned off") and are now accepted. A person refused before gets their ProxCloud user at the next sign-in.
  - **No organization has SSO:** their sessions were accepted unchecked and still are, with three differences. A
    provider you turn off in Keycloak now loses its signed-in sessions within a minute, where they lasted until they
    ran out. So does a provider you delete: a session that names an alias the realm does not hold is refused
    (`sso_idp_disabled`), where it was accepted. That includes an Admin API path that answers 404 to the API (a proxy
    that hides `/admin`): every such session is then refused. And when the API cannot read the Keycloak Admin API (a
    wrong `auth.sso.clientSecret`, an Admin API the API cannot reach), these sessions are answered `sso_unavailable`:
    after the upgrade, sign in once through such a provider, and look for
    `sso: reading the realm's identity provider` in the API log if it is refused.
  - **What turning off or deleting a provider does not end:** API tokens its accounts made (they work until their
    owner deletes them or they expire), and, while no organization has SSO, an MCP client's token without the
    `proxcloud-sso` scope on `/mcp` (sign those people out in Keycloak).
  - **Enforcement reaches these sessions:** a person whose address is in a verified domain of an organization that
    enforces SSO is refused (`sso_required`), as with a password. A session on an account that an organization's
    provider created is refused (`sso_idp_mismatch`), whether that organization enforces or not.
  - **These providers no longer bind an account.** An earlier version stored the alias of the first provider of any
    kind in the account (`ssoAlias`), which closed the account to the organization that owns its address's domain.
    Only an organization's alias is stored now, and a stored alias of another kind is read as no binding: nothing to
    migrate.
  - **An alias that starts with `org-` is never one of these.** The prefix is the product's, for the providers of
    organizations. A provider of yours with such an alias stays refused next to an organization provider: add it again
    under another alias. That alone does not bring back the people who used it. While no organization had SSO, its
    sessions were accepted and each account was bound to the old alias (`ssoAlias`), so through the new alias these
    accounts are refused (`sso_idp_mismatch`), and nothing clears that binding by itself. They can sign in with a
    password you set for them in Keycloak. To open the new alias to them, remove the binding in the database, for the
    alias of your own provider only, never for an organization's:
    `UPDATE users SET doc = doc - 'ssoAlias' WHERE doc->>'ssoAlias' = '<old alias>';`
  - During a rolling upgrade a replica of the earlier version still refuses what the new one accepts. Finish the
    rollout before you judge it.

### Fixed

- **A provider the operator adds to the customer realm works next to organization SSO** (#682,
  `internal/platform/sso/guard.go`, `internal/platform/user/user.go`). The self-hosting guide says social sign-in for
  everybody is realm configuration. The guard accepted an alias that is no organization's only while no organization
  had a provider; with one, every request of such a session was refused with `sso_idp_disabled`, after Keycloak had
  signed the person in and created the account. The guard now asks the realm about the alias (one read through the
  Keycloak Admin API, kept a minute; the answer counts only when it names the alias asked about) and judges an
  enabled provider's session like a password session: no domain
  gate, enforcement as for a password (`sso_required` for a person an enforcing organization covers, break-glass
  owners exempt), and `sso_idp_mismatch` on an account bound to an organization's provider, enforcing or not. A
  provider turned off in Keycloak, and an alias the realm does not hold (a deleted provider), are refused with and
  without organization providers; an alias in the product's `org-` namespace is never looked up and never accepted
  this way, so an organization's provider that a replica does not know yet cannot escape the verified-domain rule.
  Such a session binds no account (`users.ssoAlias` holds only an organization's alias) and joins nothing at first
  sign-in, also with an address in the verified domain of an organization that adds people on first sign-in. Whether
  an address counts as verified still comes from the token's `email_verified` alone. The console says "The identity
  provider you signed in with is turned off" for `sso_idp_disabled` and has a text for `sso_unavailable`. Checked with
  a fake Keycloak Admin API against PostgreSQL (`TestSSOGuardRealmLevelProviders`,
  `TestSSORealmLevelSessionJoinsNothing`; both fail on the previous `main`) and in
  `internal/platform/sso/guard_retired_test.go`. Not verified against a real Keycloak or on a lab
  ([Single Sign-On](web/client/src/docs/content/self-hosting/sso.md#sign-in-providers-for-everybody),
  [auth.md](docs/auth.md#per-organization-sso-guard)).
