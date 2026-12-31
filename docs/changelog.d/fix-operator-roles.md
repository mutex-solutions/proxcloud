### Upgrade notes

- **Operator roles that were given before had no effect and take effect with this version. Check the list before the
  upgrade.** Until now every account of the operator realm held every permission, whatever role the list showed. After
  the upgrade an account with a role may do what the role holds and no more, and one whose custom role no longer
  exists may do nothing.
  Read the list with `GET /api/v1/admin/admin-permissions`, or in the database:
  `SELECT id, doc->>'email', doc->>'role' FROM "adminPermission";`. Make sure that somebody who works for you now has
  the role `SUPER_ADMIN`, or no row.
- **An account that is not in the list still holds every permission**, so a new installation can be set up. An earlier
  version deleted the row of somebody whose role was revoked, so such an account holds every permission too. Disable
  it in the sign-in server, or give it a role and revoke that.
- **An older version ignores the roles.** While old and new API replicas run side by side, and after a rollback, every
  account of the operator realm holds every permission again.
- **Only an operator who holds every permission can create an Admin API key.** The role `ADMIN` no longer can.
  Existing keys work as before.

### Fixed

- **Operator roles apply.** The role under **System → Admin permissions**, built-in or custom, now decides what an
  operator may do in the console, through the operator tools of `/mcp` and with the job triggers. An action outside
  the role answers `403` with the missing permission and changes nothing. When the role cannot be read, the answer is
  `503`.
- **Give, change and revoke roles in the console.** The new tab **Operators** lists the operators and their roles. The
  menu shows the pages of the signed-in operator's role. An account whose role gives nothing is told so and can sign
  out.
- **A revoked operator has no access.** The row stays in the list with the role `REVOKED`. Nobody can change their own
  role, or give, change or revoke one that holds more than their own.
- **The audit log names the role** an operator acted with.
