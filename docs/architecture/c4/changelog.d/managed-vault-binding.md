## 2026-12-30: checkpoint Managed Vault bindings

**What changed:** The project binding store records generation intent, verified identity and atomic inventory publication. The client checks engine configuration without writes.

**Why:** A lost response does not prove a namespace is empty or owned. A retry cannot recreate an existing namespace or clear its quota history.

**Diagrams updated:** none. Updated the code view; no live provider enabled.
