## 2026-12-27: a bearer for one project

**What changed:** `pkg/auth/projecttoken.go` passes the matched route and token limits to `rbac.Decide`. The project policy asks it again with current membership and permissions. MCP tool calls take the same path. `internal/platform/project/access_tokens.go` issues and revokes tokens in a transaction with the audit event.

**Why:** a job that reads one project need not carry a personal token for every project. The new bearer form and separate `access_tokens` table keep an older API from treating it as an unrestricted token after a rollback.

**Diagrams updated:** c3-components.md (RBAC).
