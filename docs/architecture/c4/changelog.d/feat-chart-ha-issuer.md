## 2026-12-30: Include bundled sign-in in the portal preview

**What changed:** The opt-in preview configures three Keycloak pods, JDBC discovery through the configured database, a pool cap and a disruption budget when Keycloak is enabled. A private gateway can select a site load balancer class and the preview requires local delivery for external traffic.

**Why:** Sign-in needs a surviving peer during host maintenance. The private gateway's NetworkPolicy depends on preserving caller addresses.

**Diagrams updated:** none. The identity provider and private listener keep their existing trust boundaries.
