## 2026-12-30: preserve the Vault seal and its generation

**What changed:** The platform secret document can hold an authenticated blob bound to the installation, purpose and generation. A run checkpoint checks both records and refuses replacement. Recorded Vault state stops the existing lifecycle, and removal refuses a discovered Vault Raft volume.

**Why:** An empty credential record is not proof of an empty disk. The generic data deletion confirmation does not establish that a Vault installation can be recovered.

**Diagrams updated:** none. Updated the code view with the checkpoint and preservation rules.
