### Upgrade notes

- **Organization providers move to the realm's first-login flow `proxcloud first login`** (#787). With
  `auth.sso.enabled`, an organization's provider gets the flow when the organization saves it, and the API's 5-minute
  reconcile moves every older one, once the realm has the flow (the realm job of v0.15.0). Until then they keep
  Keycloak's stock `first broker login`, the API logs it and **System, Sign-in providers** shows the missing flow. The
  API never moves a provider back, also when it cannot read the flows. Trust Email stays what each organization set.

### Security

- **An organization's first sign-in no longer goes through Keycloak's stock first-login flow** (#787,
  `internal/platform/sso/service.go`). That flow has a profile page and, once the realm has a mail server, links an
  existing account by a mail link: a person who squatted an employee's address would get the employee's organization
  identity on their account. The product's flow links an existing account only after a sign-in to it, sends no mail
  and shows no profile page. Checked by `TestRepresentationNeverAutoLinks` (the flow named and what it runs in both
  realm files), `TestSSOOrganizationProviderFirstLoginFlow` (flow missing, moved by the reconcile, never back, also
  by a save with the flows unreadable, Trust Email kept) and the sign-in drill (a squatted address and the organization's first sign-in: no confirm page, no mail
  link, no link).
