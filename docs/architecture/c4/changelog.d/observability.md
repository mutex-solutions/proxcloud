## 2026-12-31: Operator and project observability

**What changed:** Each API replica can expose a private Prometheus listener and export allowlisted spans through a bounded OTLP/HTTP queue. Database health uses a connection separate from the primary pool; job and metering readings use stored data. Helm can expose the replica targets through a dedicated Service, restrict access through NetworkPolicy and render the optional Prometheus Operator resources. Compose can publish a private TLS port.

**Project metrics:** A project-scoped scrape reuses the existing authorization and token store. The `metrics` token level permits only the scrape. No provider is called; server usage comes from the sampler's verified inventory and is saved separately after metering. The three features are independently opt-in and add no billable usage.

**Diagrams updated:** C1 context, C2 containers and C3 components.
