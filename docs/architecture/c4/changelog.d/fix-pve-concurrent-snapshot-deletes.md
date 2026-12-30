## 2026-12-30: Confirm snapshot absence after a failed delete (refs #721, #677)

**What changed:** The Proxmox snapshot handler checks the live snapshot list after a failed delete, and returns not found only when the list confirms absence. It checks the snapshot's creation time before retrying a config-lock timeout. The replication and authorization answers are unchanged.

**Why:** Two requests can both see a snapshot and then race to delete it. A failed or malformed list cannot prove that the first request removed the snapshot.

**Diagrams updated:** None; no component, relationship, or storage changed. See `docs/cloud-integration.md` for the API behavior.
