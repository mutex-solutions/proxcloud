## 2026-12-06: PR #PRNUM an invitation binds to the proven address that accepts it

**What changed**
- User (component): rows only for tokens of the customer realm's issuer (`SetCustomerIssuer`); an operator token
  on a customer route is refused. One address form (`NormalEmail`) and the binding rule (`MayTakeInvitation`) for
  both invitation kinds.
- Organization and Project invites (components): the token finds the invitation, the proven address decides; the
  wrong-address answer masks the address; token lookups limited per account. A project invitation's sender is
  checked again at accept, with the require-SSO rule for outside addresses (Project invites calls the SSO component,
  new relation `sso.Service.OutsideRequiredSSO`); the organization and project memberships are added in one
  transaction. A membership made by an invitation records how the member signed in (`joined`).
- Trust boundary "Identity matching by email" in C2: behaviour change, as above.

**Why**
- v0.15.0 item P1 of the sign-in design (rules M6, M8, M9.3 and finding F15 of its security review; TD3 of the
  tenancy plan): the token alone must never admit or prove anything, one person must have one proven row, and a
  project owner must not bring an outside address into an organization that requires SSO.

**Diagrams updated:** c2-containers.md (trust boundaries table), c3-components.md (C3a: the edges to `user.Repo`,
new edge `projectinvite` to Per-org SSO; Account, User, Organization, Project invites rows)
