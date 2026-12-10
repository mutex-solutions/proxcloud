### Fixed

- **Organizations: the list of pending invitations is not stored by a cache** (#846, refs #771,
  `internal/platform/org/invite.go`, [api.md](docs/api.md)). `GET /organizations/{id}/invites` answers each pending
  invitation with its `inviteUrl`, a secret link, and set no cache header. It now answers with `Cache-Control:
  no-store`. `TestOrganizationInvitationsListAndRevoke` checks the header.
