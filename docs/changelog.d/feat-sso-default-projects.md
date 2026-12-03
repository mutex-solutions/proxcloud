### Added

- **Single sign-on: choose the projects new members join** (#648, `internal/platform/sso/service.go`,
  `internal/platform/sso/handler.go`, `web/client/src/pages/org/SsoPage.tsx`). Organization > Single sign-on has a
  "Default projects" list under Provisioning. A person the organization's provider adds on first sign-in also joins
  the projects picked, with the project role Member. This happens only at that first sign-in, and nobody already in
  the organization is changed. The API took `defaultProjectIds` before, but the console never sent it, so every save
  from the console cleared the list. `PUT /organizations/{id}/sso` now keeps the stored list when the body leaves the
  field out and clears it on `[]`. It answers `400` for an id that is not a project of the organization: such an id
  was stored unchecked before, and one made the first sign-in join no project at all. A project deleted or moved to
  another organization since the save is left out at sign-in and on the page.
  `TestSSODefaultProjectsKeptClearedAndChecked`, `TestSSOProvisionDefaultProjectsStillInOrg` and
  `e2e/sso-default-projects.spec.ts` check it. Not verified on a lab.
