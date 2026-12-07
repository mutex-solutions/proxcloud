## 2026-12-07: PR #789 sign in with Google on the portal's own page

**What changed**
- Client SPA (C4 code, sequence d): the sign-in page lists the providers of the public `GET /api/v1/auth/providers`
  and sends `kc_idp_hint` with an alias of that answer only; the page that asked for the sign-in travels in the OIDC
  state and is restored by the router only as a path of the console (`lib/signin.ts`).

**Why**
- v0.15.0 item P3 of the sign-in design: a person who uses Google signs in from the portal's page without a Keycloak
  page, an invitation link survives the sign-in, and neither a URL alias nor a return path can send the browser
  elsewhere.

**Diagrams updated:** c4-code.md (sequence d, the paragraph on providers for everybody)
