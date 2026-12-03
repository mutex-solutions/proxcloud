### Changed

- **Organizations: a member is added by invitation (#592).** `POST /organizations/{id}/member` `{email, role,
  projectIds}` no longer adds the account. It stores an invitation for the address and answers `202` with it (`id`,
  `email`, `role`, `expiresAt`, `mailConfigured`, `inviteUrl`), the same answer whether or not an account has the
  address, so the route no longer tells a caller which addresses are registered. The invitation lasts 7 days and is
  mailed with the new `send_invite_to_organization` template (seeded at startup). The person joins, with the role
  and the projects asked for, when an account whose address the identity provider has verified as the invited one
  accepts it: `GET /organization-invites/mine`, `GET /organization-invites/{token}`,
  `POST /organization-invites/accept/{token}`, `POST /organization-invites/decline/{token}`, and in the customer
  console on the start page or at `/join-organization?invite-token=…`. Accepting checks again that the sender may
  still give the role. The customer console's "Add existing user" is now "Invite to organization". The operator
  console's and the Admin API's member add still add directly. A script that called the route and expected the
  member to exist right after must now have the person accept.
