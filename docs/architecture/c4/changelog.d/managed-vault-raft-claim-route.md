## 2026-12-31: operator authorization for the pending Raft claim

**What changed:** The admin route requires a current installation revision, operation and namespace UID before reaching the existing locked claim lifecycle. Intent and outcome events replace generic response-body audit.

**Why:** Separate namespace preparation from the PVC side effect. Neither operation admits a consumer, creates a new release pin or activates Vault.

**Diagrams updated:** None; updated the code view.
