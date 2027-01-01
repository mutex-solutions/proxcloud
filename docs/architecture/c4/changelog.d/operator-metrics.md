## 2026-12-31: Private operator metrics listener

**What changed:** An operator's Prometheus can scrape each API replica directly. The optional listener uses a dedicated bearer and supports certificate reloads. `internal/observability` records requests and upstream attempts in a replica-local registry.

**Why:** Operators can monitor the API without exposing process statistics through the public gateway. Pool statistics come from memory; a separate connection probes PostgreSQL so pool saturation does not look like a database outage.

**Diagrams updated:** c1-context.md, c2-containers.md (C2a), c3-components.md (C3d).
