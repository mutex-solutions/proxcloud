### Upgrade notes

- **`POST /admin-api/v1/users` refuses an `email` that is not an address** (refs #889,
  `internal/platform/adminapi/users.go`). A create whose `email` is not one bare address (a display name, a list of
  addresses, white space inside, an empty local part or domain) or is longer than 255 bytes answered `200` and stored
  the user; it now answers `400 email is not a valid address`, stores nothing and makes no login at the identity
  provider. The MCP tool `create_user` calls the same route. Users already stored with such an email are not checked or
  changed. A client sends the bare address.

### Fixed

- **Admin API: user create checks that `email` is an address** (refs #889, `internal/platform/user/user.go`,
  `internal/platform/adminapi/users.go`, `internal/platform/mcp/tools_admin.go`,
  `web/admin/src/docs/content/reference/users.md`). The create checked only that the email was not empty. It now asks
  `user.IsAddress` (`net/mail`, one bare address, no white space, at most 255 bytes: the limit the shipped identity
  provider puts on a user's email) before the duplicate check and the login. A domain without a dot (`jane@corp`) is
  accepted, as the identity provider accepts it at sign-up. The MCP tool `create_user` and the `users.md` sample said a
  create without `sub` generates one; they now say the login is made at the identity provider and its id becomes the
  `sub`. `TestIsAddress*`, `TestAdminAPIUserCreateRefusesAnEmailThatIsNotAnAddress`,
  `TestAdminAPIUserCreateRefusesAnAddressOverTheLimit` and `TestAdminAPIUserCreateAcceptsAnAddress`
  (`test/integration/adminapi_user_email_test.go`) hold it. Not verified on a lab.
