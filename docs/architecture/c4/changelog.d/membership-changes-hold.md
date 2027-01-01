## 2026-12-31: Membership, invitations and roles are decided under the organization's member lock

**What changed:** An invitation's accept, decline, revoke and replacement, and the operator's add to a project, decide under the lock `org-members:<id>`, and an accept writes the membership and deletes the invitation in one transaction. Adding or removing a member deletes the organization's invitations of their address. The operator's project move settles memberships and credentials as the customer's move does (`project.SettleOperatorMove`). `org.InviteLimiter` bounds the invitations one account sends, in memory per API replica. No new tables or services.

**Why:** A change of membership that was answered as done has to hold against a request that runs at the same time and against what was left from before.

**Diagrams updated:** none.
