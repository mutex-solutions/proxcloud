## 2026-12-30: resolve managed Vault operations under the installation fence

**What changed:** The project resolver calls the site evidence gate before login, verifies the exact namespace and scoped policy, then holds the result through token revocation and a fresh project check. Only explicit enable may initialize the project inventory.

**Why:** A provider row, saved client or previous role decision is not a current authorization. Revocation or evidence failure must suppress the staged result.

**Diagrams updated:** none. Updated the code view; no site is automatically offered.
