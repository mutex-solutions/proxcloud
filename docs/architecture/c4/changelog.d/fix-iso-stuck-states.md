## 2026-12-31: Ways out of unconfirmed ISO attaches, removals and copies

**What changed:** Eject settles the attach intent of a stopped server once its current and pending configuration show no disc and no task is active; a clear refusal by Proxmox settles it at once. The operator route for ISO attempts accepts `gone` for a pending removal whose original storage cannot be read: it commits the end of the charge, the removal of the row and the audit record together. The admin console shows these attempts. A URL import is detached from its HTTP request, as catalog imports are, and still ends when the API drains.

**Why:** These states had no exit except deleting the server or calling the API by hand, so an ISO stayed billed and blocked project and provider removal.

**Diagrams updated:** None; no container or connection changed.
