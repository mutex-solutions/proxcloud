### Upgrade notes

- **`POST /admin-api/v1/users` refuses an `email` that is not an address** (#912, refs #889,
  `internal/platform/adminapi/users.go`). A create whose `email` is not one bare address (a display name, a list of
  addresses, white space inside, an empty local part or domain) or is longer than 255 bytes answered `200` and stored
  the user; it now answers `400 email is not a valid address`, stores nothing and makes no login at the identity
  provider. A create whose address a stored user holds in another letter case answers `409 A user with this email
  already exists.` before any login is made, where it stored a second user (with `sub`) or answered `400` with the
  database's words (without). The MCP tool `create_user` calls the same route. Users already stored are not checked or
  changed. A client sends the bare address.

### Fixed

- **Admin API: user create checks that `email` is an address** (#912, refs #889, `internal/platform/user/user.go`,
  `internal/platform/adminapi/users.go`, `internal/platform/mcp/tools_admin.go`,
  `web/admin/src/docs/content/reference/users.md`). The create checked only that the email was not empty. It now asks
  `user.IsAddress` (`net/mail`, one bare address, no white space, at most 255 bytes: the limit the shipped identity
  provider puts on a user's email) before the duplicate check and the login. A domain without a dot (`jane@corp`) is
  accepted, as the identity provider accepts it at sign-up. The MCP tool `create_user` and the `users.md` sample said a
  create without `sub` generates one; they now say the login is made at the identity provider and its id becomes the
  `sub`. `TestIsAddress*`, `TestAdminAPIUserCreateRefusesAnEmailThatIsNotAnAddress`,
  `TestAdminAPIUserCreateRefusesAnAddressOverTheLimit` and `TestAdminAPIUserCreateAcceptsAnAddress`
  (`test/integration/adminapi_user_email_test.go`) hold it. Not verified on a lab.
- **Admin API: the user list's `email` filter and the create's duplicate check ignore letter case** (#912, refs #889,
  `internal/platform/adminapi/users.go`, `internal/platform/mcp/tools_admin.go`,
  `web/admin/src/docs/content/reference/users.md`). `GET /admin-api/v1/users?email=` compared the value as given, while
  the create stores the address in lower case, so an address typed in another case found nobody and the create then
  answered `409`; the create's duplicate check looked for the lower-case address only, so a row that holds it in mixed
  case (the operator console's user edit stores it as typed) did not block a second user. Both now use one match in any
  letter case. A filter of only white space, or longer than 255 bytes (`user.MaxAddress`, the create's limit too),
  matches no user without asking the database, and a failed list no longer answers the database's words. The list's
  match and the create's duplicate check read the whole `users` table rather than the `email` index (about 60 ms a list
  and 45 to 59 ms a create at 100,000 users). `TestAdminAPIUserEmailFilter*` and
  `TestAdminAPIUserCreateRefusesAnEmailHeldInAnotherCase` (`test/integration/adminapi_user_email_test.go`) hold it. Not
  verified on a lab.
