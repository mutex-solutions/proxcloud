## 2026-12-12: PR #926 Backport user deletion and Admin API routing to the 0.15 line

**What changed**
- The operator console and Admin API remove a deleted user's organization and project memberships through the shared membership write (#901).
- For an unknown route, the authenticator now uses the mounted router's not-found response, including the Admin API's `NOT_FOUND` response (#905).

**Why**
- A deleted account must not leave roles behind. Clients also need a consistent error format for each API.

**Diagrams updated:** `c3-components.md` (Authenticator and Organization). No new service or trust boundary.
