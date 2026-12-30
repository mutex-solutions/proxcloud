## 2026-12-30: Customer ISO provider prerequisites

**What changed:** The admin connection test checks a dedicated customer ISO store, the portal and auxiliary credentials' storage grants, and the exact build and storage visibility of each online node. The media offer switch uses a fresh check against the stored provider and a synthetic ISO no larger than a NoCloud seed. Seed placement excludes the customer store even when sales are off.

**Why:** An upgrade or configuration edit must not admit customer media on a node that has not demonstrated that it opens the file as a raw, read-only CD. Seed CDs and Kubernetes bootstrap media must not land on a customer store.

**Diagrams updated:** C3 Proxmox provider components table.
