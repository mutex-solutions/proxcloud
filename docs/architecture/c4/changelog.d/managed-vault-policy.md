## 2026-12-30: separate Vault permissions and session checks

**What changed:** The RBAC matcher excludes Vault from legacy wildcards. The SSO service has a strict customer-session check without stale-rule fallback.

**Why:** A general cloud grant or a role made before Vault existed must not expose a secret.

**Diagrams updated:** none. Updated the code view; no new service.
