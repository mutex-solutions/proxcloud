## 2026-12-29: the project role OWNER is decided on the locked project

**What changed**
- `project.Policy.OwnerCheck` asks `rbac.Decide` for every permission a project `OWNER` holds before the role is given, changed or taken away.
- `project.Service` changes members under the lock of the organization (`org.Repo.InOrganization`) and the lock of the project row. Status changes and renames no longer write the members.

**Why**
- `project:manage_members` alone was enough to give a role that holds more. A write from an earlier read could undo a role change.

**Diagrams updated:** none. The RBAC row in `c3-components.md` names the check.
