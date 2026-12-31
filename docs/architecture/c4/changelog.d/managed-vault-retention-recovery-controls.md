## 2026-12-31: Vault retention and recovery checks

- Persist the backup window and snapshot ownership outside the bucket. Bounded maintenance expiry uses the internal-store provisioner, not the writer or reader, and only acts on protected versions or reserved upload keys.
- Seed synthetic controls in two root-only OpenBao mounts. Bind the KV version and Transit ciphertext to each verified snapshot and check them after isolated restore before advancing recovery.
- Seed one more root login, `pc-vault-recovery`, that can only replace the SecretIDs of the three service logins. A restore uses it, since a snapshot brings back the SecretIDs of its time and no other login may change them.
