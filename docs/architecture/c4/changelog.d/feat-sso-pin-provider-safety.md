## 2026-12-07: PR #775 the API pins the safety fields of the realm's providers for everybody

**What changed**
- Per-org SSO (component, C3): `platform.go` pins the flows, sync mode, Trust Email, essential claim, login hint,
  link-only and stored tokens of the customer realm's Google, Microsoft and GitHub instances in the reconcile loop,
  audited; turns Microsoft and GitHub off while the realm verifies addresses by mail; the guard refuses such an
  instance whose Trust Email or sync mode differs; the sweep also removes empty accounts these providers made in an
  enforcing organization's domain.
- API routes (C2): `GET /api/v1/auth/providers` (public, the portal's sign-in buttons) and
  `GET /api/v1/admin/sso/platform` (operator, read only).
- Trust boundary "Operator's realm-level IdP to customer realm" in C2: the pinned fields replace the operator's hand.

**Why**
- v0.15.0 item P2b of the sign-in design (rules M2, M4, M7 point 8, M9.1, M13 and finding F3 of its security review):
  a provider for everybody must never vouch for an address it does not check, rewrite an address, or join an existing
  account without a sign-in to it, whatever was set by hand in Keycloak.

**Diagrams updated:** c2-containers.md (routes table, trust boundaries table), c3-components.md (Per-org SSO row)
