## 2026-12-30: private Managed Vault client

**What changed:** Added a private mTLS transport, namespace creation and identity checks, and KV v2 reads, conditional writes and restore. There is no runtime registration.

**Why:** A project re-enable must not inherit an old namespace, and a concurrent write must not silently overwrite a newer version. Fixed errors exclude path labels, values and upstream bodies.

**Diagrams updated:** none. The code view describes the dormant client boundary.
