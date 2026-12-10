## 2026-12-06: PR #744 the API answers 404 for a path no route serves, without a credential too (no new element)

**What changed**
- Authenticator (`pkg/auth/auth.go`, `Enforce`): behaviour change. Without a valid credential, a path the API router
  has no route for under any method answers the router's `404` envelope instead of `401`. `Enforce` reads the route
  table of the chi router it runs in (`routed`) and runs no handler for such a path. A path a route serves still
  answers `401`. Row Authenticator of c3-components.md.
- No container, component or relation is added or removed.

**Why**
- An MCP client that probes discovery paths on the API host (`/.well-known/oauth-authorization-server`,
  `/register`) read the `401` as a sign-in request or a failure; with a credential the same paths answered `404`.

**Diagrams updated:** none (c3-components.md, row Authenticator).
