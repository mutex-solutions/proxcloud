## 2026-12-30: Bind volume identity to holder task settlement

**What changed**
- The project API and verified PVE inventory issue optional disk UIDs. PostgreSQL retains a `volumeIdentity` issuance receipt and enforces one live projection per UID.
- For a tracked move, the holder journal records the selected row, UID, revision, carrier generations and disk maps before dispatch. Settlement updates the projection and journal in one lease-checked transaction. Billing uses the original row ID even after recovery changes the current row ID.

**Why**
- A Proxmox volume locator can be reused. A row change is not a disk deletion or a new charge. Unknown outcomes retain the last projection and block adoption by slot.

**Diagrams updated:** None. No new container or network edge. See [volume identity](../../../pve-volume-identity.md) for migration and qualification limits.
