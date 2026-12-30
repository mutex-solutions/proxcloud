## 2026-12-30: separate Vault claim creation from disk provenance

**What changed:** The namespace producer can hand a protected enrollment to a separate create-only PVC step. A successful API-server creation receipt settles a Pending claim, not a CSI volume or a trusted workload. See [claim preparation](../../../managed-vault-raft-claim.md).

**Why:** A retained claim discovered by name, even if Bound, must not authorize initializing a prior installation's media.

**Diagrams updated:** None; the private deployment topology is unchanged.
