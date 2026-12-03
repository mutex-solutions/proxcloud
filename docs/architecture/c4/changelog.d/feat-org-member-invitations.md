## 2026-12-03: organization members join by invitation (refs #592, no new element)

**What changed:** no container or relation; the Organization component gains `invite.go` and the collection
`organizationInvite`. `POST /organizations/{id}/member` stores an invitation (email, role, projects, token, sender,
expiry of 7 days) and mails it with `send_invite_to_organization` through the mail service the project invitations
already use; it no longer writes `organization_members`. `/organization-invites/*` lets the invitee list, accept and
decline. Accept writes the membership through `Repo.AddMember` and the projects through the project service, as the
direct add did. The operator console's add (`admin.organizationAddMember`) is unchanged.

**Why:** the direct add put any verified account into an organization without its consent, and its `400` for an
unknown address told any account that can create an organization whether an address is registered.

**Diagrams updated:** `c3-components.md`, the Organization row.
