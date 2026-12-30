## 2026-12-30: Outbound policy cleanup follows VM identity (refs #721, #709)

**What changed:** The Proxmox sync removes the policy of a swept, unfinished build only when its provider, project, VM number, UUID, and pre-destroy timestamp match. Reconciliation of stale policies also matches the UUID of the record it read before deleting it.

**Why:** The VM number can be assigned to a new server before cleanup completes. An older sync must not delete the new server's record. No container or component changed.

**Diagrams updated:** `c4-code.md`, outbound policy table and server-create sequence.
