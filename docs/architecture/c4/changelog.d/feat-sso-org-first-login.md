## 2026-12-07: PR #787 organization providers on the product's first-login flow

**What changed**
- Per-org SSO (component, C3): an organization's Keycloak instance names `proxcloud first login` when the realm has
  it, on save and moved by the reconcile loop, else Keycloak's stock flow; never moved back, also
  when the flows cannot be read.
- Trust boundary "Tenant IdP to customer realm" in C2 and the SSO login sequence in C4: the flow an organization's
  first sign-in goes through.

**Why**
- v0.15.0 item P5 of the sign-in design (rule M7 point 7, finding F1 of its security review): the stock flow links an
  existing account by a mail link once the realm has a mail server and shows a profile page.

**Diagrams updated:** c2-containers.md (trust boundaries table), c3-components.md (Per-org SSO row), c4-code.md (SSO
login sequence)
