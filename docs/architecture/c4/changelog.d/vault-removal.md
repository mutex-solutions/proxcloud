## 2026-12-31: remove, delete and transfer project Vaults

**What changed:** A Vault binding has two more phases, `removing` and `deleting`, and leaves a tombstone. The maintenance job `vaultRemovals` ends removals, also those that a project's deletion starts. The provisioner login and the private edge allow DELETE on one exact namespace path. An organization move changes the owner of each binding in its own transaction and blocks the logins.

**Why:** A project with a Vault could not be deleted, and after a move nobody could open its Vault. The journal gets the deletion before OpenBao does, so a restored snapshot cannot bring a removed namespace back unnoticed, and an absent namespace counts as deleted only after that entry.

**Diagrams updated:** none. Updated the code view for `vault_removal.go`.
