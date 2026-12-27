## 2026-12-28: Service account registry and sandbox logins

**What changed:** The registry token service and E2B API check the service account and its project, organization and level on each use. Disabling or deleting an account, moving its project, or deleting its project revokes its logins with its access tokens. Older API replicas cannot look up the registry tokens, and reject the sandbox key format. Registry fronts already in use keep accepting the same token format.

**Why:** Automation can keep working when the member who issued its credentials leaves, without inheriting that member's rights.

**Diagrams updated:** none; the registry token service and E2B API rows in c3-components.md changed.
