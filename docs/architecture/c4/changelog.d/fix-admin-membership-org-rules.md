## 2026-12-03: operator membership writes go through the organization's rules (#620, refs #586, no new element)

**What changed:** no container or component. Admin → Organization is now a relation: the operator's
`PUT /admin/organizations/{id}/member/{sub}/role` and `POST /admin/organizations/{id}/member`
(`internal/platform/admin/organization.go`) call `org.Repo.ChangeMemberRole` and `org.Repo.AddMember`
(`internal/platform/org/membership.go`) through a field of `admin.Repo`, in place of their own writes to
`organization_members`. `POST /admin/project` (`admin/projectmut.go`) refuses a `userIds` entry who is not a member of
the organization, with the check `POST /admin/projects/manage` already makes.

**Why:** the operator writes skipped the rules #586 put on the customer console. An operator could demote the only
owner, after which nobody could grant `OWNER` again; a re-added former member got their old project `OWNER` rows back;
and the project create wrote memberships for people outside the organization, which open nothing since #586.

**Diagrams updated:** `c3-components.md`, the Organization row names `membership.go` and its writers.
