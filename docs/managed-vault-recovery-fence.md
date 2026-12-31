# Managed Vault: who may reopen a restored region?

**Status: an operator can restore a snapshot on a new disk
([procedure](#restore-a-snapshot-on-a-new-disk)). The cutover that opens Vault
again is not implemented, so the site stays closed after it.** A
successful restore puts bytes back. It does not reinstate a customer's right
to use an old token, login or grant. The v0.21 design (§6.1–6.2) makes export
the only off-host backup operation; it does not require a new online witness
on every normal read. It does require isolation before recovery and current
authorization before cutover. The serving implementation requires the
[independent file anchor](vault-continuity.md); missing configuration never
selects a less restrictive recovery or access mode.

## Restore a snapshot on a new disk

Use this when the Raft disk is lost or damaged, or when its data must go back to
an earlier time. It closes Vault for **every** project of the location, and what
was written after the snapshot is lost. You need an interactive operator session
with service management permission, the recovery kit with its private key, and
the [independent continuity storage](vault-continuity.md) open in the portal. If
the portal database or the backup bucket was put back too, first
[fence the case by hand](vault-continuity.md#starting-a-recovery-case).

1. **Look.** `GET /api/v1/admin/platform/installations/{id}/vault/recovery`
   changes nothing. It returns `rev`, `clusterId`, the verified `snapshots` with
   `takenAt`, and the IDs of the affected `projects`. The loss window goes from
   the `takenAt` you choose to the moment you close Vault.
2. **Open the kit.** Decrypt the recovery kit and copy its `challenge` value. The
   portal compares it with the confirmed kit: it proves that the only file that
   can open the backups without the portal is still usable. Do not send any other
   value of the file.
3. **Close and choose.** Send `POST` to the same path:

   ```json
   {
     "rev": 12,
     "snapshot": "2026-12-31T06:00:00.123456Z",
     "kitChallenge": "0123456789abcdef0123456789abcdef",
     "portalUntouched": true,
     "journalUntouched": true,
     "confirm": "RESTORE VAULT pi-1234abcd FROM 2026-12-31T06:00:00.123456Z"
   }
   ```

   Set `portalUntouched` (the portal database) and `journalUntouched` (the
   backup bucket) to `true` only for what was **not** put back from a copy. Leave
   out what you do not know. The answer has `phase` and `caseId`. A wrong kit, an
   unreadable snapshot or too little room for the disk is refused before anything
   closes.
4. **Continue.** Send `{"caseId": "…"}` to `POST .../vault/recovery/continue`.
   Each call goes as far as it can and says in `waiting` what it waits for. The
   same call again resumes, also after a restart of the portal.

| `phase` | What happened |
| --- | --- |
| `recovery_fenced` | Vault is closed. The old voter is being stopped: Argo CD's application first, then the StatefulSet. It goes on only when no pod uses a Vault disk. |
| `source_stopped` | The claim of the next disk is made, `raft-r1-bao-<installation>-0` for the first restore. A claim that is not from this case is left alone and its number skipped. |
| `target_claimed` | The voter starts on the new disk with the same seal and certificates. Its only login may put a snapshot in and nothing else. |
| `starting_target` | The disk, the seal, the pods and the login of the empty voter are checked. |
| `target_ready` | The next `continue` starts the restore in the background. |
| `restore_posting` | The snapshot is read, checked and sent, once. The restored voter gets new service logins and passes the checks below. |
| `restore_stopped` | The stored snapshot is not the recorded one or could not be read, so nothing was sent. `continue` tries again. |
| `restore_uncertain` | The answer was lost. `continue` asks the new voter and never sends again. If the original cluster does not answer there, [replace the case](vault-continuity.md#starting-a-recovery-case). |
| `rebuild_grants`, `replay_journal`, `owner_review` | The data is back on the new disk. The value says which access work is left. Vault is still closed. |

The portal never deletes a Raft claim here: the old disk and the disk of every
replaced case stay. A machine that is lost with the old voter blocks the first
phase, because its pod can still write. Make sure that the machine is off before
you delete that pod by hand. A restore needs the recorded `vault` namespace with
its TLS Secrets; it does not rebuild a lost platform cluster. A Vault with
[three voters](managed-vault-raft-claim.md#three-voters) cannot be restored this
way yet: the request is refused before anything closes.

## Minimum recovery procedure

1. **Fence outside what is being restored.** Before starting a recovered
   portal database, bucket or Bao target, isolate every region entry point,
   including private maintenance access except for the restore operator.
   Stop writes, issuance, billing sampling and scheduled jobs; keep the old
   voters and their disks isolated. Verify the fence on every replica. A
   `restore_posting` row in a restored database cannot fence an old running
   portal by itself. If the region cannot be isolated, stop the recovery.
2. **Identify the restore scope.** Record the installation, cluster, seal,
   affected namespaces, snapshot and backups used. Determine separately
   whether the portal DB or the versioned fence prefix is known untouched
   from the actual recovery history. A typed acknowledgement, matching
   numbers, an export hash or a valid seal is not that history. Unknown is
   treated like both restored. Never accept a request-supplied journal head.
3. **Verify, then choose the next task.** On the isolated voter, confirm the
   original cluster ID, unseal and audit sink. Read the exact saved KV
   control version and decrypt the pre-snapshot Transit control ciphertext
   from the protected receipt. Both checks use installation-owned test data,
   not customer data. A different value, a missing control or a failed
   decryption stops recovery without another POST. Use the same two checks
   after a one-voter patch while mutations and issuance are still frozen. Each
   snapshot repeats them with the control of the last verified snapshot and
   is not taken if they fail.
   Use the protected head and exact
   conditional journal records, including their installation and cluster,
   digest chain and absence of a suffix. If an untouched journal is ahead,
   verify that it extends the protected portal prefix before replay. A
   verified equality with one known untouched source permits rebuilding
   grants; it does **not** permit reads. Unknown, forked, missing or behind
   history goes to **owner review**, not automatic replay or attaching old
   namespaces. A past export proves a prefix existed, not that it was last.
4. **Do not revive credentials.** Quarantine unrecognized namespaces.
   Verify project binding and fresh generation, invalidate old sessions,
   disable restored app logins, rotate service credentials and reconcile
   revocations and deletion receipts before any cutover. For ambiguous
   history, require fresh project-owner review of current membership and
   reissue app credentials; do not reuse membership from the suspect DB as
   proof of who the owner is. Verify audit writes and complete a new backup.
   No automatic or manual “ready” flag substitutes for these checks.

| Code seam | What it does today |
| --- | --- |
| `platformlife.VaultJobs.BeginVaultRecovery`, `ContinueVaultRecovery`, `RestoreVault` | Open a case in the independent storage and then in the portal, stop the source, prove an empty voter on a new disk, record `restore_posting`, verify the exact source, and consume the case's one dispatch permit before the POST. A portal rollback cannot restore the permit. Old cases without dispatch evidence, successful restores, ambiguous results and lost final checkpoints all remain closed; no retry or cutover. |
| `VaultBackup.AppendFence` / `WalkFence` | Conditional append, exact readback and verification against a protected prefix. A consistent earlier prefix still verifies after both local copies roll back. |
| `VaultFenceState.Next` | Chooses `owner_review`, `replay_journal` or `rebuild_grants`. None authorizes access. The operator says what was put back when the case is opened; it is no proof. The journal head always comes from the independent storage, never from a request. |
| `Store.VaultAccessFence` / `VaultBackupReadiness` | Check local protected state only. Neither detects both local copies reverting together. The serving gate also checks the independent file anchor; these helpers alone are not that gate. |

Before supporting a cutover, test restoration of the **portal DB itself**
while ingress stays fenced, not just Raft restore. Test a lost posting result,
shared rollback to a matching older head, a same-sequence fork, a journal
ahead of the DB, a recreated item at the same path and an old app token. No
read, issuance or job should resume on any replica while review is pending.

## Service credentials during recovery

A snapshot brings back the SecretIDs of its time. The restore therefore gives
the restored voter new ones for its three service logins
(`pc-vault-provisioner`, `pc-vault-evidence`, `pc-vault-snapshot-reader`):

1. Before the restore, the portal makes the new SecretIDs and saves them
   sealed with the recovery case. A repeat of the same case uses the same ones.
2. When the original cluster answers on the restored voter, the portal logs in
   as `pc-vault-recovery`, adds each new SecretID, proves that the login works
   with exactly its own policy, and then removes every other SecretID of that
   login.
3. With the new evidence login it checks the audit sink and the two controls
   of step 3 above. Only then do the new logins replace the stored ones. If
   something fails, the stored logins stay and the site stays closed.

`pc-vault-recovery` is made with the installation and can do nothing but this.
It cannot change a policy, the break-glass login or itself. The portal keeps
its SecretID sealed and uses it only in a recovery case. It does not change,
because every kept snapshot and export needs it: treat a leak of it like a
leak of the provisioner login and keep the private edge closed to others.

The ordinary break-glass login can only reissue the provisioner SecretID. Do
not widen its policy and do not use the restore token for this. To remove a
SecretID does not end a token that it has issued: keep access closed until the
longest lease is over (45 minutes). Take a fresh verified snapshot before a
cutover.

## Requirements for independent rollback detection

This is a stronger requirement than operator-controlled regional recovery.
Two identical earlier local copies contain no evidence that later state ever
existed. The design specifies **no** independently provisioned backend for
this purpose. Neither another prefix on the same RustFS cluster, a tenant
bucket, a key-bearing cluster backup, the portal audit table nor a signed
but old export qualifies. Keep a continuity supplier absent rather than
installing a callback that returns success on local equality.

Any alternative authority would need all of the following **before** use:

- An independently administered rollback domain and durable authenticated
  enrollment bound to installation, cluster and seal. An absent enrollment
  on a used site is quarantine, never first use. Define recovery and seal
  rotation without resetting or forking history.
- Strongly consistent reads and conditional advance from the exact previous
  sequence **and digest** to its one verified successor. Readers cannot
  advance the authority; ordinary writers cannot erase, rewind or rebind it.
  Durable acknowledgement, uncertain responses and exact idempotent retry
  must be specified by the backend. No custom signing format is necessary.
- Cover every access-changing path. Under the regional lock: record the
  pending intent, append and verify the journal, durably advance the
  independent head **before the security effect**, then apply and settle the
  portal head. Revalidate the lock before effects; an unknown result,
  unanchored change, lost authority or unequal head keeps admission closed.
  A delayed mirror after applying a revocation leaves an unsafe window.
- Prove independent retention and recovery in a drill. The existing AWS SDK
  v2 conditional append/readback in `vault_journal.go` and scoped clients in
  `vault_retention.go` are useful building blocks for a *separate* suitably
  provisioned service. The managed internal store is versioned and mutable
  by its administrator; no Object Lock, off-site durability or independent
  rollback protection is established by that code.

If the independent mount can roll back with the two local copies,
the shared rollback cannot be detected. Do not open the site.
