## 2026-12-31: Private monitoring in Helm and Compose

**What changed:** Helm can expose each API pod through a headless Service and NetworkPolicy, with an optional ServiceMonitor. Compose can publish a private TLS port. Trace export and customer project scrapes are separate opt-ins.

**Why:** Prometheus needs to scrape each replica's counters without sending its bearer through the public gateway.

**Diagrams updated:** c2-containers.md (C2c, deployment notes).
