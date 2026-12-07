### Upgrade notes

- **The API sets the safety fields of the customer realm's Google, Microsoft and GitHub providers** (#775). With
  `auth.sso.enabled`, at API start and every 5 minutes, every provider of these three kinds outside `org-` gets the
  flows `proxcloud first login` and `proxcloud post login` (each only when the realm has it), sync mode Import, Trust
  Email on for Google and off for Microsoft and GitHub, the essential claim `email_verified=true` on Google, Pass
  login_hint on, and link-only and stored tokens off. Each change is audited with the value it replaced
  (`sso.platform_provider_pinned`). Client ID, secret, enabled, hidden and the Microsoft tenant stay as you set them;
  other kinds are not touched. With **Verify email** on in the customer realm, Microsoft and GitHub providers are turned
  off, audited. Accounts a hand-added Microsoft or GitHub provider with Trust Email on already made keep their verified
  flag: look at them in the user list. The two flows need the realm job of v0.15.0 (`view-realm` for the service
  account); without them the providers keep their flows and **System, Sign-in providers** says so.

### Added

- **System, Sign-in providers in the operator console, and the portal's list of sign-in buttons** (#775,
  `internal/platform/sso/platform.go`, `handler.go`, `kcadmin.go`,
  `web/admin/src/pages/system/SignInProvidersPage.tsx`). `GET /api/v1/admin/sso/platform` (`admin:sso:manage`, read
  only) lists the realm's providers for everybody: kind, state, whether it has a portal button, the redirect URI to
  register, the number of linked accounts and warnings (a flow missing, fields set back in the last 24 hours, Microsoft
  on a tenant other than `consumers`, a provider turned off for **Verify email**, password registration with no mail
  server, a mail server next to an organization provider on the stock first-login flow). `GET /api/v1/auth/providers`
  (public) lists the Google providers that are on, not hidden, with Trust Email and sync mode at the pinned values, as
  `[{alias, name, kind}]`.

### Changed

- **Single Sign-On (self-hosting docs)** (#775, `web/client/src/docs/content/self-hosting/sso.md`, `docs/auth.md`): the
  pinned fields, the operator's list, the table of what each provider proves; an unverified address is let in by
  **Create user**, never by ticking **Email verified**; no realm mail server or **Verify email**; the known issue of an
  invited address Google does not vouch for; what enforcement does not cover (sandbox API keys, an outside member with
  `organization:manage_roles`) and that a break-glass owner's API tokens pass it.

### Fixed

- **The 5-minute sweep reads every account linked to a provider, not the first 1000** (#775,
  `internal/platform/sso/kcadmin.go`). An account an organization's provider made for an address outside its domains
  stayed when Keycloak listed it after the first 1000 accounts of that provider.

### Security

- **Providers for everybody: the fields that decide what an address proves are no longer the operator's hand** (#775,
  `internal/platform/sso/platform.go`, `guard.go`, `service.go`). Between two checks the guard refuses the sessions of a
  Google, Microsoft or GitHub provider whose Trust Email or sync mode differs from the pinned value
  (`sso_idp_disabled`). The 5-minute sweep also removes an account a provider for everybody made for an address in the
  verified domain of an organization that enforces SSO, when it has no ProxCloud user, no credential and no second link.
  Checked by `internal/platform/sso/platform_test.go` (the linking table, one row per cell; the pins; the guard's
  pinned-field refusals) and `test/integration/sso_platform_test.go` (pins written back and audited,
  tenant and other kinds untouched, flow missing, **Verify email**, guard rows next to and without an organization
  provider, sweep rows, the operator's list and the public list).
