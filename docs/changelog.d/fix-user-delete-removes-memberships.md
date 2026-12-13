### Upgrade notes

- **A user delete now removes the user from every organization and project, and refuses an organization's only owner**
  (#901, refs #889, `internal/platform/adminapi/users.go`, `internal/platform/admin/user.go`). An integration or a
  runbook that deletes users through `DELETE /admin-api/v1/users/{id}` gets a new answer, `409 Cannot remove the last
  owner`, while the user is the only owner of an organization: give it another owner, or delete it in the operator
  console once it has no projects. The console's delete answers `400 An organization must keep at least one owner: this
  user is the only owner of "<name>"`. Members lists get shorter after a delete. Memberships left by deletes made before
  this release stay: remove those `sub`s from the organization before a user with the same `sub` is created again.

### Fixed

- **A deleted user no longer stays a member** (#901, refs #889, `internal/platform/org/membership.go`,
  `internal/platform/adminapi/users.go`, `internal/platform/admin/user.go`, `internal/platform/mcp/tools_admin.go`,
  `docs/api.md`, `docs/auth.md`, `web/admin/src/docs/content/reference/users.md`, the console's delete dialog and mock).
  The Admin API's and the console's user delete removed the login and the user row only. Memberships are kept by `sub`,
  so the organization still listed the deleted `sub` with its role, and a user created later with the same `sub` was a
  member again without anyone granting it. Both deletes now check first that the user is nobody's only owner, remove the
  login as before, and then, in one transaction, remove the user from each organization through the write the customer
  console's and the Admin API's member removal use (`org.Repo.RemoveMemberChecked`, which takes the organization's
  projects with it), from any other project, and delete the row. No transaction is open while the identity provider is
  asked. A refusal changes nothing, except when the user became an organization's only owner while the delete ran: then
  the login is already gone; give the organization another owner and send the delete again. A delete that fails after
  the login was removed (`502`, or a failed database part, now answered without the database's message) keeps the rest,
  and sending it again finishes it. `TestAdminAPIUserDelete*` and `TestAdminConsoleUserDeleteLeavesNoMembership`
  (`test/integration`) hold it. Not verified on a lab.
