## 2026-12-31: platform chart pins for services gateway 0.5.5 and database chart 0.8.2

**What changed**
- The platform BOM pins services gateway 0.5.5 and database chart 0.8.2. The two gateway pods are replaced one after the other. Existing databases keep their chart.

**Why**
- The gateway takes object names with a percent sign and limits the connections of one source address. The database chart keeps the scheduled backups of a database that loses its schedule and closes the peer ports of Kafka and OpenSearch.

**Diagrams updated:** none. The connections stay the same. Updated the gateway's description in `c2-containers.md`.
