## 2026-12-29: Maintenance access to managed Kubernetes APIs

**What changed:** Kubernetes uses the same location setting as managed databases. The Application stores the customer list separately from the effective API source ranges. Regular sync updates only those lists and waits for pending work. The console shows maintenance access separately from customer entries.

**Why:** A restricted cluster's API must still admit the portal for tasks such as checking StorageClasses. Platform addresses provide that access without changing open clusters, chart pins, worker templates or API server pods.

**Diagrams updated:** none.
