## 2026-12-31: Vault reads share one proof of the site

**What changed:** `VaultJobs.WithVaultRead` admits logins, reads, lists, encryption and decryption on one live site check, kept in memory for at most 30 seconds and refreshed in the background from the last verified journal head. These requests share the project lock; changes keep it exclusively. Repair of a pending item and the session count have their own locks. Maintenance that retries revocations and pending items waits for its turn instead of trying once.

**Why:** Two reads of one project excluded each other, and each repeated two service logins, the cluster inspection and a walk of the whole journal. The protected record and the independent head are still compared before and after every read.

**Diagrams updated:** None. Updated the Vault code view.
