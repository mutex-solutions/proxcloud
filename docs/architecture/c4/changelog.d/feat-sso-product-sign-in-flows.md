## 2026-12-07: PR #768 the customer realm's sign-in flows in the realm job

**What changed**
- Keycloak (container): with per-org SSO the realm import (chart Job, Compose `keycloak-config`, the development
  `docker-compose.yml`) adds the flows `proxcloud first login` and `proxcloud post login`, keeps the address fixed
  (username editing off, Update Email disabled), makes names optional, takes `manage-account-links` out of
  `manage-account`, and never deletes a flow (`IMPORT_MANAGED_AUTHENTICATION_FLOW=no-delete`). The
  `proxcloud-idp-admin` service account also reads the realm (`view-realm`).
- Trust boundary "Operator's realm-level IdP to customer realm" in C2: the flows offered to such a provider, the
  address its holder cannot change.

**Why**
- v0.15.0 item P2a of the sign-in design (rules M3, M9.2, M10.5 and M12, findings F1, F5 and F11 of its security
  review): a provider for everybody must never join an existing account without a sign-in to it, must not skip the
  account's one-time code, and the address, now the lookup key, must stay fixed. The realm gets no mail server, so
  Keycloak's mail link stays off.

**Diagrams updated:** c2-containers.md (Keycloak row, trust boundaries table)
