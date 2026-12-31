## 2026-12-31: Site ISO catalog in the admin console, with removal

**What changed:** The provider's Storage tab in the admin console lists reviewed releases and catalog operations, imports a release by ID, records the licence acknowledgement and removes unused imports. Removal reuses the project ISO deletion: it fences new claims in the row, checks the recorded cluster, storage backing and file identity and all current and pending VM references, deletes the file, then the row.

**Why:** Operators could only use the catalog through the API and had no way to free the space of an imported installer. Rows without an import journal stay undeletable because nothing proves who owns the file.

**Diagrams updated:** C3 Proxmox provider components table.
