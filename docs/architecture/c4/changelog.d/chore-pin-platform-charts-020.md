## 2026-12-31: platform chart pins for the gateway, databases and provider rights

**What changed**
- The platform BOM pins services gateway 0.5.4, database chart 0.8.0 and platform chart 0.1.11. The gateway pods roll. Existing databases keep their chart.

**Why**
- The gateway logs each customer request for the usage meter. New databases can take query statistics and MariaDB plugins, and the Database provider may read a Node to check them.

**Diagrams updated:** none. The connections stay the same. Updated the chart descriptions in `c2-containers.md`.
