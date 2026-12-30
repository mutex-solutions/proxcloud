## 2026-12-30: Managed Vault revocation records and sealed export

**What changed:** The backup client can append numbered events conditionally, check the journal against an external head and bundle it with a verified snapshot and manifest. Forget receipts bind the project, item, path digest and creation time.

**Why:** Restored data can predate a revocation. A gap, replaced entry or mismatched item must stop recovery rather than restore old access or delete a replacement secret.

**Diagrams updated:** none. Updated the code view for the private journal and export operations.
