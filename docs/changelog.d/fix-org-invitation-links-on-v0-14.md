### Fixed

- **Organizations: the link of a pending organization invitation can be read again** (#819, refs #798,
  `internal/platform/org/invite.go`, `web/client/src/pages/org/MembersPage.tsx`, [api.md](docs/api.md)): since
  `v0.14.0`, where organization invitations came (#627), the link was answered once, by `POST
  /organizations/{id}/member`, and shown once, in the dialog that made the invitation. An inviter who closed the dialog
  before copying it had nothing to send, and on a site without mail the link is how the invitation reaches the invitee.
  Now `GET /organizations/{id}/invites` answers the organization's pending invitations, oldest first, each with its
  link: `id`, `email`, `role`, `projectIds` (`null`: every project), `invitedBy`, `expiresAt`, `mailConfigured`,
  `inviteUrl`, with `Cache-Control: no-store` since the links are secrets. It needs `organization:manage_members`: a
  member without it gets `403`, and a caller outside the
  organization `400`, as the other organization routes answer. An invitation that was accepted or declined, or is past
  its end, is not listed. The Members page shows them under "Pending organization invitations" with Copy link, to a
  caller the route answers, and reads the list again after an invitation is made. The section is shown only while the
  last read of the list succeeded: after a read that is refused or fails it is not shown, as on a first read that fails
  (see #822). The route and its answer are those of #771; #771 also adds revoking, which is not in this change. So of
  the known issue of `v0.14.0` ("An inviter cannot list or revoke a pending organization invitation") the list is done
  here and the revoke is not: without #771 an invitation cannot be revoked, and inviting the same address again
  replaces it. No stored document changes. `TestOrganizationPendingInvitationsAreListed` checks the list, its order,
  what leaves it and who is refused. The console's `first-time-user` flow, which checks the section and the copied
  link, was run locally: no CI job runs the console's flows. Not verified on a lab.
