### Added

- **Console: the account page shows a person's sign-in methods and tells them when one was added** (#736,
  `internal/platform/account/signin_methods.go`, `internal/platform/sso/kcadmin.go`, `cmd/api/main.go`,
  `web/client/src/pages/account/AccountPage.tsx`, `web/client/src/lib/auth.tsx`, `docs/auth.md`). A new card lists the
  identity-provider links Keycloak holds for the account (`GET /api/v1/account/sign-in-methods`, read with the SSO
  service account): provider, the account's name there, and when it was added. The first read records the links; a link
  the previous read did not have writes one `SIGN_IN_METHOD` line in the person's security log and a notice on the page
  for 30 days. The read also runs at the console's sign-in, so a link attached during a sign-in is logged then: the
  console now posts `/user` at each sign-in, not once per browser tab. A method is known by the provider's fixed id,
  never by email. See only: removing a method comes later. Keycloak's own "Linked accounts" page is going away, and this
  is where a person sees their methods from now on. Without the SSO service account the route answers `501`.
