## 2026-12-30: verify Managed Vault snapshot transfers

**What changed:** The snapshot path uses separate writer and reader identities on the internal store, known-length multipart transfers, budget checks and exact-version readback. A failed operation produces no manifest.

**Why:** A successful S3 upload or multipart ETag alone cannot prove the correct bytes were retained. A backup must leave space for WAL and other store users.

**Diagrams updated:** none. Updated the private backup code view.
