## 2026-12-31: Restore from an exported Vault copy

**What changed:** `VaultBackup.version` and `verify`, which only a recovery uses, read an operator-mounted export when there is one. Snapshots, admission and export call `storedVersion` and `verifyStored` and always use the object store. The export manifest records the journal head at the time of the snapshot.

**Why:** The recovery could only read the original bucket, so an off-site copy was of no use once that bucket was lost.

**Diagrams updated:** none. Updated the code view.
