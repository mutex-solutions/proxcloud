## 2026-12-31: Abandon an unpublished Vault onboarding

**What changed:** `Store.AbandonVaultOnboarding` is the only way to end a recorded Vault generation, and only before publication. A new onboarding phase, `abandoning`, closes the recorded workload for every other step. Deletes carry the UID that was recorded or checked. The journal, the independent continuity scope and the portal's journal head are kept.

**Why:** The record of an onboarding holds every settings change, Apply and Remove. A lost answer at the namespace or claim intent, or a voter that never starts, therefore blocked the installation with no way back.

**Diagrams updated:** none. Updated the code view.
