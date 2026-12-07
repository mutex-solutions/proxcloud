### Added

- **Sign in with Google on the portal's own page** (#789, `web/client/src/pages/Login.tsx`, `src/lib/signin.ts`). The
  sign-in page shows **Continue with Google** for each provider of `GET /api/v1/auth/providers` and goes straight to
  Google with that alias as `kc_idp_hint`; an alias in the page's URL is never used. **Continue** with an address
  whose domain has no organization SSO stays on the page and offers the buttons for that address (`login_hint`) and
  **Use a password**. With no provider listed the page is as before. A sign-in that starts from an invitation link
  offers only Google and the password page, and comes back to the invitation.
- **Create your organization in one click** (#789, `web/client/src/pages/Home.tsx`): the first-run form comes filled in
  with "<name>'s organization" and a project named `default`.

### Changed

- **Invitation pages** (#789, `web/client/src/pages/JoinProjectPage.tsx`, `Home.tsx`): an invitation for another
  address shows the API's sentence with the address partly hidden and **Switch account**, which ends the sign-in
  service's session and brings the next sign-in back to the link. The start page of an account whose address is not
  confirmed says why it shows no invitation.

### Security

- **The page a sign-in comes back to is a path of the console only** (#789, `web/client/src/lib/signin.ts`,
  `src/App.tsx`): it travels in the sign-in's state, must start with exactly one `/` and parse on the console's own
  origin, and is navigated by the router; anything else goes to `/`. Checked by `web/client/e2e/login.spec.ts`.
