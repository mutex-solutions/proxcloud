## 2026-12-31: A project ends its own Vault review

**What changed:** `project/vault_review.go` compares the restored namespace with the project's ledger (`vaultLedger.reconcile`), shows the difference with the current members, and opens the binding after a confirmation of exactly that view. The ledger keeps unknown names as quarantined: they count toward the limits, are expected by the meter's inventory check, and are not billed or readable. The cutover uses the same comparison, and retries when Vault or the database does not answer.

**Why:** The cutover left every unproven project closed, and removal was the only way out. Only the project knows which names it still wants and who may have access.

**Diagrams updated:** none. Updated the code view.
