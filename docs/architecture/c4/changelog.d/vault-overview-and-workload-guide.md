## 2026-12-31: Vault overview with price, backup age and connection

**What changed:** `GET /project/{id}/vault` also returns the current rate of the billing profile, the last meter observation of the namespace, the last verified snapshot, the number of voters and, by right, the next login expiry and the connection of the verified workload edge. `vaultProvider.describe` reads them inside the site admission; `vaultSummary.current` removes the connection and the expiry if the rights shrank meanwhile. `VaultJobs.VaultBackupTaken` gives the snapshot time without other parts of the protected record. The metadata tool for MCP keeps its own closed answer.

**Why:** A customer could enable Vault without seeing its price or backup age, and had to ask the operator for the address that every workload needs.

**Diagrams updated:** none. Updated the code view.
