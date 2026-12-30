## 2026-12-30: Project GitHub builds links

**What changed:** The console separates GitHub's callback from OIDC. The project handler verifies the caller and current builds App, consumes the exchange once, and replaces the grant with a subset of GitHub's user-authorized list. A project holds at most one flow and one saved grant. Both repository lists are encrypted; no GitHub user token is persisted.

**Why:** Registering an App or knowing an installation ID is not a project manager's consent to share repositories. Each project must be explicitly offered linking; only its manager can select repositories.

**Diagrams updated:** none. See the project repository selection row in `c3-components.md`.
