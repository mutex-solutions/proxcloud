## 2026-12-31: separate Vault metadata from credential routes

**What changed:** A single customer MCP tool reaches a dedicated GET with exact project, service and location selectors. The portal checks site and recovery records without logging in to OpenBao. The tool re-encodes four bounded counters only.

**Why:** A metadata read must not become a route to a secret, path, login, policy or credential, even if the console response grows.

**Diagrams updated:** none. Updated the code view.
