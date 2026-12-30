## 2026-12-30: scope Vault backup principals and capacity

**What changed:** Managed Vault can prepare a versioned internal bucket and two limited accounts over the same private TLS transport. Capacity admission includes two temporary slots and the WAL and free-space reserves. Health checks use the latest verified receipt.

**Why:** A backup writer must not delete prior copies, and a fixed-size internal store must not accept a schedule that crowds out database recovery.

**Diagrams updated:** none. Updated the code view for the private backup policies.
