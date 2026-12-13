### Upgrade notes

- **Consoles: an identity provider of your own must answer `prompt=none`** (#900, refs #888, `docs/auth.md`). Behind a
  provider other than the product's Keycloak (`keycloakx.enabled: false`), every new tab of either console now sends it
  one authorization request with `prompt=none`. Without a session it must answer `login_required`,
  `interaction_required`, `consent_required` or `account_selection_required`; any other error shows "The sign-in did not
  finish" on the login page of every new tab. Check it before the upgrade. Keycloak as the product installs it (chart or
  Compose) needs nothing.

### Fixed

- **Consoles: a page opened in a new tab signs in by itself and stays that page** (#900, refs #888,
  `web/admin/src/App.tsx`, `web/admin/src/lib/auth.tsx`, `web/admin/src/lib/signin.ts`, `web/admin/src/pages/Login.tsx`,
  `web/client/src/App.tsx`, `web/client/src/lib/auth.tsx`, `web/client/src/lib/signin.ts`,
  `web/client/src/pages/Login.tsx`, `docs/auth.md`, `docs/configuration.md`, `docs/testing.md`). A regression since
  v0.13.0, which keeps the session in the tab only (#580): a page opened with Ctrl-click or Cmd-click, a bookmark or a
  pasted link showed the login page and waited for a click, and in the admin console the sign-in then ended on the
  dashboard. Such a tab now signs in once through the identity provider's own session, a redirect with `prompt=none` and
  no page shown there, and ends on the page asked for, with its query string and hash. When the provider has no session
  for the person (`login_required`, `interaction_required`, `consent_required` or `account_selection_required`) the
  login page shows on that page with no error, and a sign-in from there ends on it; any other sign-in error is shown
  there, in the admin console too. A session the provider ends later (a sign-out in another tab, a timeout) shows the
  login page with no error in both consoles; the customer console said "The sign-in did not finish" there before. One
  attempt per tab: a reload, a session the API refuses later or a sign-out shows the login page and starts no new one;
  the attempt is marked in the tab's `sessionStorage`. The page to come back to travels only in the sign-in's own state,
  kept until the callback as for any sign-in, and is restored only as a path of the console. `/docs` never starts a
  sign-in, and the customer console's invitation links keep their own sign-in page, without the attempt. Checked against
  a real Keycloak by `web/admin/e2e-keycloak/new-tab.spec.ts` (`npm run test:keycloak` in `web/admin`) and
  `web/client/e2e-keycloak/new-tab.spec.ts` (`npm run test:keycloak-theme` in `web/client`), and the return path guard
  of the admin console by `web/admin/e2e/signin.spec.ts` (`npm run test:e2e`, mock mode). No CI job runs any of these
  tests: they are run by hand, and CI runs only the consoles' build and `test:smoke`. Not verified on a lab.
