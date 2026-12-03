### Fixed

- **The operator console writes memberships under the organization's rules** (#620, refs #586,
  `internal/platform/admin/organization.go`, `internal/platform/admin/projectmut.go`). Three operator paths wrote
  memberships directly, outside the rules #586 gave the customer console:
  - *Role change* (`PUT /admin/organizations/{id}/member/{sub}/role`) had no last-owner check, although the 0.13.0 upgrade
    notes and `docs/auth.md` say the last owner cannot be demoted. An operator could demote the only `OWNER`; after that
    nobody in the organization could grant `OWNER` again (only an `OWNER` grants it), and the operator's project
    create for that organization answered `400 Organization has no owner`. The change now goes through
    `org.Repo.ChangeMemberRole`: taking `OWNER` from the only owner answers `400` ("An organization must keep at least
    one owner"), and a change to a role with fewer permissions resets the member's project `OWNER` rows as on the
    customer console. That now includes `OWNER` to `ADMIN`, which the operator path did not reset. An organization
    already left with no owner gets one back on the same page: set a member's role to `OWNER`, which the operator
    path still allows.
  - *Add member* (`POST /admin/organizations/{id}/member`) left the person's rows from an earlier membership in the
    organization's projects, so a former project `OWNER` was `OWNER` again. It now goes through `org.Repo.AddMember`,
    which deletes those rows in the same transaction. The person starts with no project; add them to projects from
    the project's members in the operator console (`POST /admin/projects/manage`). This changes what the operator
    re-add in the 0.13.0 note "Former members lose the projects" gives back: no old row and no old role.
  - *Project create with `userIds`* (`POST /admin/project`) made anybody a project member, and since #586 such a row
    opens nothing. A `userId` who is not a member of the organization now answers `400` before anything is written,
    as `POST /admin/projects/manage` does.

  `TestOperatorMembershipWritesKeepTheOrganizationRules` checks the three; each of its parts fails on the previous
  `main`. Not verified on a lab.
