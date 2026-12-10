### Added

- **CI: the sign-in flows drilled against a real Keycloak** (#785, `test/sso-drill`, job `sso-drill` of `test.yml`,
  `.github/scripts/ci_changes.py`, `docs/ci-release.md`, "The sign-in drill"). The job starts the Compose install's
  Keycloak, realm job and seed, the API of the change and fake identity providers (Google's host names and an
  organization's own issuer), then signs in as the console does: a new person with Google never gets a Keycloak page;
  an invited address accepts; a second provider with the same address joins the same account only after a sign-in to
  it; another identity, an identity with no address or an unproven Google address makes no account and links
  nothing; a password account whose holder links Google stays unproven; the address cannot be changed from Keycloak's
  account pages; OTP is asked after a Google sign-in; an organization that enforces its own provider refuses Google
  for its domain and a squatted address is never linked by mail; GitHub is turned off while Verify email is on; the
  realm job run again keeps hand-made flows and providers, and killed half way the API's reconcile puts the product's
  flow back. Two races (two tabs with one new identity, two providers with one new address) run 50 times each and
  must end with one account and one link. On a pull request the job runs for a change of a Keycloak or realm job pin,
  the realm files, the API's sign-in code or the drill; it runs in every full run and every night.
