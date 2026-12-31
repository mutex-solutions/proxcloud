## 2026-12-31: resume Vault grant changes and revoke native sessions

**What changed:** Vault maintenance checks the independent head before it appends a pending login intent, verifies the journal, then blocks the grant before committing the portal head. A separate one-minute job retries verified role, policy and session cleanup, including login issuance that failed before its handles were saved. A blocked session leaves its token digest, so an older replica also refuses it. Human and application sessions share a quota and use opaque revocation handles. Human reads recheck current membership, rights and strict SSO.

**Why:** A lost response should neither revive a grant nor permanently block unrelated projects. Revoking one session needs no regional journal entry because a restore changes the namespace generation.

**Diagrams updated:** none. Updated the code view.
