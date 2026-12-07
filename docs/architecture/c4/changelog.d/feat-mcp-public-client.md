## 2026-12-07: PR #776 a public MCP client in the customer realm, one authorization server in the MCP metadata

**What changed**
- Keycloak (container): the realm import (chart Job, Compose `keycloak-config`, the development `docker-compose.yml`)
  creates the public client `proxcloud-mcp` in the customer realm on every install: PKCE S256 required, the standard
  flow only (no password grant, no implicit flow, no service account), redirect URIs `http://127.0.0.1/*` and
  `http://localhost/*` only. The operator realm gets none.
- proxcloud-api (container), route `/mcp`: the RFC 9728 metadata names one authorization server, the customer realm.
  The operator realm is no longer listed beside it.

**Why**
- v0.15.0 item L4 of the MCP start-up study: the OAuth sign-in of an MCP client ended before the browser (3.1 s,
  dynamic registration refused by the realm's default policies), and a client offered two realms took the first, so an
  operator's sign-in landed in the customer realm. Operators use an Admin API key: the admin routes take no token of an
  MCP client.

**Diagrams updated:** c2-containers.md (route table row `/mcp`, Keycloak row)
