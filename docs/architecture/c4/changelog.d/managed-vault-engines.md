## 2026-12-30: verify Managed Vault engines and key settings

**What changed:** The private client compares namespace creation and readback identities, rejects locked or tainted namespaces, resumes pending KV v2 and Transit setup and checks the resulting configuration. Key management and workload operations use separate calls.

**Why:** Partial provisioning must not replace an engine. Workload encryption must not create a key, and missing key flags cannot prove that export and plaintext backups are disabled.

**Diagrams updated:** none. Updated the code view; no live service is registered.
