## 2026-12-31: Organization invitations and SSO default projects follow what their sender sees

**What changed:** `org.Policy.VisibleProjectIDs` answers which projects of an organization a person may put others into. `org.Handler` asks it for the sender when an invitation is made and again when it is accepted, and `sso.Service.Put` asks it for a project that is added to the default projects. `org.Policy` grants the `ADMIN` role only for somebody who sees every project.

**Why:** `organization:manage_members` and `organization:manage_roles` are permissions on the organization. They do not open its projects.

**Diagrams updated:** none.
