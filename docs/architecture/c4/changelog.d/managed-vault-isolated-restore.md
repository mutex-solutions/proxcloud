## 2026-12-30: isolated Vault restore checks

**What changed:** Restore checks controller-supplied freeze and custody evidence and the protected manifest before a normal restore. It withholds the last bytes if the second version-specific read differs. A rollback decision distinguishes owner review from journal replay and grant rebuilding.

**Why:** A rolled-back snapshot can contain withdrawn grants. Completion of the transport cannot authorize reopening a project or a second restore attempt.

**Diagrams updated:** none. Updated the restore checks in the private client code view.
