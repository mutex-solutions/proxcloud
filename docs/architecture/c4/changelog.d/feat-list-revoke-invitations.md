## 2026-12-07: PR #771 list and revoke pending organization invitations

**What changed**
- Organization (component): `GET /organizations/{id}/invites` lists the pending invitations and `DELETE
  /organizations/{id}/invites/{inviteId}` revokes one, for holders of `organization:manage_members`; revoking takes
  what removing a member with the invitation's role takes. A revoked token admits nobody.

**Why**
- v0.15.0 item T5 of the tenancy plan (gap 9, decision TD4): an organization had no way to see or take back an
  invitation it sent, and the console invited to every project.

**Diagrams updated:** c3-components.md (Organization row)
