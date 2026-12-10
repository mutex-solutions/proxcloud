### Added

- **Organization invitations: list and revoke the pending ones, and pick the projects in the invite dialog** (#771,
  `internal/platform/org/invite.go`, `web/client/src/pages/org/MembersPage.tsx`). `GET /organizations/{id}/invites`
  answers the organization's pending invitations with their links, and `DELETE /organizations/{id}/invites/{inviteId}`
  revokes one: its token then admits nobody. Both need `organization:manage_members`; revoking also takes what
  removing a member with the invitation's role takes, so an invitation to `OWNER` is revoked by an `OWNER` only. The
  Members page lists them under "Pending organization invitations" with Copy link and Revoke, and "Invite to
  organization" sends the projects ticked (the page's project by default) in place of every project. The section is
  shown only while the last read of the list succeeded: after a read that is refused or fails it is not shown, as on a
  first read that fails, and a Revoke confirmation open at that moment closes (see #822). The audit log records
  `REVOKE_INVITE`. `TestOrganizationInvitationsListAndRevoke` checks the scope, the role checks and the revoked token.
  The console's `first-time-user` flow, which checks the section and the confirmation after a refused read, was run
  locally: no CI job runs the console's flows. Not verified on a lab.
