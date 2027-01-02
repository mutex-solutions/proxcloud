# Ordinary server seed CD safety (Phase 1)

This is **not** CAPMOX bootstrap ISO handling and does not sanitize live user-data after boot.
A server's CD is still plaintext on its shared storage. Protect that storage from every tenant path,
including public-NIC routing, SNAT and NFS exports. Keep shared storage for migration/HA; changing the
seed to node-local or HTTP on a static network would break existing lifecycle semantics.

## What changed and why

`pveSeedIdentity` holds the installation's random identity. `pveSeedArtifact` commits an exact
`pcseed-v1-<installation-128bits>-<artifact-128bits>.iso` name **before** uploading. DB identity plus
an exact random artifact row is ownership authority, not the prefix or VMID. The journal contains no
payload or credentials. Retain these tables with database backups; do not clone a portal DB into a
second active writer against the same cluster. Missing identity or mismatched rows are never adopted.

The active `pveServerSeed` remains the encrypted rebuild source. Its iid changes only on explicit
rebuild; ordinary NIC reseeding keeps it. Retiring an explicitly deleted server revokes delivery but
preserves ciphertext until cleanup succeeds. An unproven absence or a missing cache row
cannot strip an active source. A stale source read cannot overwrite a newer iid/ISO under the seed lock.

Every delete or empty-CD fallback goes through one gate:

1. Exact canonical owned name and journal row for this installation and provider. After the upload task
   succeeds, the portal records the ISO's size and `ctime`. It checks the size against the uploaded bytes
   and verifies and records SHA-256 if the store lists it. Each scan must match this original evidence.
   Missing evidence or a different file at the same path requires operator inspection, not a new grace period.
2. No uncertain upload/attach/delete task. Journal `mutationPending=true` is committed before mutation, and the
   task Proxmox answers with is recorded for an upload, for a write to the VM's config and for the removal of a CD. A request that Proxmox
   refuses (401, 403, or 400 with parameter errors) started no task and ends the fence at once. Sync ends the fence
   of a recorded task that has stopped once the original VM is proven gone, or, for a config write, once the unlocked
   VM's config names the CD neither in effect nor as a pending change. This only lets the next seed of that VM go on: the ISO stays until the other
   conditions here hold. A removal touches the CD alone, so sync needs only the end of its task: it records the CD as
   deleted or emptied, or starts the 24 hours again if the task failed. An answer that was lost, without a task, remains operator-reconciliation work, not a
   timer-based delete.
3. Same site and storage definition as at creation. A named cluster must still have quorum and the same
   name, members and addresses. A standalone node has no cluster row. Both `/cluster/status` and `/nodes`
   must show just the original node online. Its name, address and Proxmox root CA fingerprint must match.
   Missing original identity permits normal creation and rebuild but disables automatic cleanup. Never fill
   in an old journal entry from today's site settings.
   Proxmox lists the content types, content directories and nodes of a store in another order in every answer. The order
   does not count, but every value does: another path, server, export or type, or a content type or node added or
   removed, is a changed definition. A CD made before v0.20.0 has a fingerprint of one unknown order. The sync tries up to
   604,800 orders, which is all seven content types with five nodes, and then records the new form. For a store with
   more, see [Operator status and recovery](#operator-status-and-recovery).
   Cluster name/membership is a drift fingerprint, not a cryptographically unique cluster UUID. Replacing
   a cluster with identical names/IPs/backing under the same trusted endpoint remains coordinated operator
   work; restoring old DB/storage together must not be used to reuse a retired filename.
4. Current, pending and snapshot config reference scans of all VMs and templates that the token sees, which is every
   one of the cluster or the [proof with the default grants](#proof-with-the-default-grants). Any matching random
   filename on **any** storage vetoes, including a physical NFS/CephFS alias. No DNS resolution or guessing
   storage aliases is needed. LXC/unknown guest types conservatively block this first implementation.
5. Two no-reference observations separated by 24 hours and an immediate fresh recheck. Observed reference,
   ACL change, malformed/null response or failed read resets evidence and prevents erasure. A guest whose lock says that its
   configuration may be half written (a clone, a restore, a rollback, a migration), or a list of guests that changes during
   the scan, prevents erasure in that pass only: the first observation stands. A backup or a snapshot, also one that was cut
   off and left its lock or an incomplete snapshot, leaves the configuration whole: that guest is read like any other. A
   [lock that nobody holds](vm-inventory-safety.md#a-lock-that-nobody-holds) is named to the operator.
   Each scan must find the exact ISO on its store and prove the original VM's SMBIOS UUID is gone, even
   under another number. Earlier CDs of a rebuilt VM stay until the VM is gone. A
   replacement VM with the old number does not keep the old CD alive. Sync retires the old rebuild source
   as soon as it proves absence, even if a later read fails. It keeps the encrypted data until every CD
   for that source has been removed or emptied. Sync can finish retirement from the exact journal entry
   after an interrupted cleanup. URL seeds and older sources still require the separate reader and a free VMID.
6. Sync checks the portal token's rights on each seed store and rechecks the whole batch before any write.
   `Datastore.Allocate` allows physical deletion. With only `Datastore.AllocateTemplate`, the portal replaces
   the CD with an empty one instead. An unexpected denial stops the pass. The next pass checks permissions
   and references again. Sync removes or empties at most four CDs per provider per pass and logs each result. All CDs
   of a pass are judged by one read of each guest, and those to be removed by a second, fresh one.

The delete of a server never removes its CD at once. It retires the source and makes the first observation; the sync
removes the CD after the 24 hours. If the delete could not make that observation, the next sync does. CDs that v0.19.0
or later made and left with the reason `cannot verify Sys.Audit on /access` go the same way after the upgrade to v0.20.0:
the first sync starts their 24 hours, then four go in each sync. Nothing has to be granted or started for it. CDs made
before v0.19.0 can have the same reason, but they stay until an operator [removes them](#cds-made-before-v0190).

The PostgreSQL advisory lock serializes this provider's seed writers and cleanup across replicas.
Scheduled cleanup looks for candidates without a lock. If it finds any, it tries the lock once and
skips a busy provider until the next pass. Under the lock it checks ownership and references again.
The scheduled pass writes a non-expiring `pveSeedOperation` claim only while it removes or empties
CDs and records the results, not while it scans or records evidence before removal. If the lock
connection dies before the claim commits, the pass stops. After commit, the claim prevents a second
holder entering, and cleanup can still record completed removals and remove their source rows.
A crashed writer or a failed claim release blocks later seed operations of the provider until the claim ends. Until then a
server create there that needs a seed fails at once and can be ordered again later. Sync ends the claim
in two cases, and a holder that still runs then starts no further write:

- The journal names the claim of each write. When sync ends the fence of a recorded task (gate 2), it removes the claim that
  began it in the same transaction.
- Nobody holds the provider's lock, the claim is older than 15 minutes, and no write that it began is without a known end.
  The API logs `ended the claim of an operation whose process is gone`.

The claim of a server rebuild stays for the rebuild's next run. A claim with a write whose end is unknown stays for an
operator. An unknown seed task also blocks the other CDs of the same VM, and the inventory of its project waits
([vm-inventory-safety.md](vm-inventory-safety.md#a-start-up-cd-write-without-a-known-end)). It does not hold another VM that
Proxmox gave the same number later: the journal records the SMBIOS UUID of the VM with the write. An entry without `vmUuid`
holds every VM of its number, as before v0.20.0.
A backup, a restore and a server's delete do not hold the lock or a claim while they run, so other servers' creates and
deletes go on. The delete takes both only to release the server's own seed. A version before v0.20.0 held them for the
complete action. A claim that such a version left ends in the second way at the first sync after the upgrade.
Backup and restore commit a `pveSeedRecoveryPin` under this lock **before dispatch**. A pin retains all
seed generations for that VMID on that provider, including after DELETE_BACKUP or VMID reuse. Other VMs'
CDs are still checked against every live guest and snapshot. Do not share a seed CD between VMs: an archive
of a different VM does not pin the CD after the last live reference is gone.
The lock does **not** coordinate independent portals or external administrators. PVE DELETE/overwrite has no atomic unreferenced-file CAS. Privileged external
operators must coordinate seed attachments and cluster/storage reconfiguration; this is a trusted-ops
boundary, not an atomic global safety guarantee. Without a store digest, size and `ctime` cannot distinguish
a replacement with identical metadata. Never attach or reuse a retired random artifact name.

## Proof with the default grants

The [documented grants](proxmox-permissions.md) hide every guest outside the portal's pools from its token, so it cannot
show that it sees them all. It does not have to. The name of a CD is random and was given to one VM only, and what the
portal clones, restores or turns into a template from that VM stays in the project's pool. Without a separate reader the
portal token therefore proves, for each CD:

- It holds `VM.Audit` on the project's pool, propagated, as `/pool` gives it.
- No guest that it sees names the CD in its current, pending or snapshot config or has the SMBIOS UUID of the CD's VM.
- The VMID of the CD's VM is free (`GET /cluster/nextid?vmid=<id>`, which Proxmox answers from the whole guest list for
  every user), or a guest that the token sees has it. If a guest that the token cannot see has the VMID, for example the
  same VM after a move to another pool, the CD stays.

What this cannot see: a VM that an operator cloned by hand from a customer's server to a place outside the portal's
pools while the CD was attached. Such a clone names the CD of the original. Take the CD out of the clone, or use the
separate reader below. A CD in a clone holds the customer's start-up data in any case.

## Optional complete inventory reader

A separate read-only user with a privilege-separated token can read every guest of the cluster, also those outside the
portal's pools. A normal site does not need it. Once it is configured it has to prove that it sees everything, and a
failed reader never falls back to the portal token. Do not widen the grants of the portal token for this: its role
deliberately hides system VMs. No grants change automatically.

Required effective grants on **both** the inventory user and token of the separate reader:

| Path | Read privilege | Propagate |
|---|---|---|
| `/` | `Sys.Audit` | not required |
| `/access` | `Sys.Audit` (full ACL tree) | not required |
| `/nodes` | `Sys.Audit` | yes |
| `/vms`, `/pool` | `VM.Audit` | yes |
| `/storage` | `Datastore.Audit` | yes |

No `Permissions.Modify`, storage allocation, console, guest-agent, VM config or power privileges are
needed by the reader. This is broad **read** access: VM configs can contain seed URLs/password hashes;
trust it accordingly and never expose it to guests. The client uses only GET with the same provider
endpoint/CA/fingerprint policy, never a new URL or remote-exec helper.

Configure through the existing provider advanced JSON/API read-modify-write surface:
`config.metadata.seedInventoryTokenId` and **encrypted** `secret.seedInventoryTokenSecret`.
Do not put the secret in config, shell arguments, screenshots, logs or documentation. Preserve the rest
of metadata and secret fields. Token rotation does not change artifact ownership.

Completeness proof deliberately does not use the no-path `/access/permissions` map: PVE omits empty
NoAccess shadows there. It verifies exact `/access` Sys.Audit, reads the full `/access/acl`, then checks
effective audit rights at **every** VM, pool, node and storage ACL path, including restrictive children.
Pools must pass the right on to their members. Each listed VMID is checked too. Lack of any grant blocks
cleanup. The [customer ISO storage](customer-iso.md#set-up-the-provider) is no exception: leave the reader the
audit right it inherits there. Confirm coverage against an independent root read-only manifest, including a VM outside all
portal project pools, before considering this operationally enabled. No new grant is applied here.

## Operator status and recovery

`GET /api/v1/admin/service/{id}/seed-cleanup` requires `admin:service:read`. It returns reader-configured,
attached/pending/emptied/deleted counts, pending artifact identities, provider recovery pins, operation
start/state and fixed/sanitized reasons—no seed contents, full VM config, token or credential. It is a read-only status, not an erase/adopt endpoint.
The existing provider Test connection also directs operators to this status. Sync retries known journal
artifacts; it never inventories/adopts arbitrary `pcseed-*` files on a shared store.

- **Missing permission:** the pending reason names the privilege and path. For the portal token compare with
  [the documented grants](proxmox-permissions.md), for a separate reader with the table above, then sync.
- **A guest that the portal token cannot see holds the VM number:** look at that VMID as an administrator. If it is the
  original server in another pool, the CD is in use. If it is another guest, the CD goes once the number is free, or use the separate reader.
- **`seed storage definition changed`:** the store's entry in `/etc/pve/storage.cfg` is not the one the CD was made with.
  If you changed it and the file is still on it, put the old values back and sync. The other cause is a CD made before
  v0.20.0 on a store with more content types and nodes than the sync can try. If you know that the store never changed,
  or the old values cannot come back, remove the CD by hand with the four steps of
  [CDs made before v0.19.0](#cds-made-before-v0190). CDs made since v0.20.0 do not depend on the order.
- **Unknown mutation:** inspect the exact PVE task/actual+pending configs on the original cluster and all
  references. After proving every matching task finished and original ownership/backing unchanged, an
  operator may reconcile that artifact's `mutationPending` and status in the DB under the seed lock.
  This lists the open writes for a VM number. One without a UUID holds each VM that gets the number:

  ```sql
  SELECT id, doc->>'vmUuid' AS vm, doc->>'projectId' AS project, doc->>'state' AS state, doc->>'volume' AS volume
    FROM "pveSeedArtifact" WHERE doc->>'serverId' = '<number>' AND doc->>'mutationPending' = 'true'
      AND doc->>'state' NOT IN ('deleted', 'emptied');
  ```

  There is intentionally no automatic age-based escape or force-delete API.
- **Stuck operation claim:** pause competing seed operations, prove the original process and all its PVE
  tasks have ended, then reconcile the exact `pveSeedOperation` row under the seed lock. Never clear a live
  claim. Only a claim with a write whose end is unknown needs this: sync ends any other dead one. Before clearing a recovery pin, check all archives and tasks for that VMID.
  Deleting one visible backup is insufficient. No force-clear API.
- **Older CDs:** an entry without upload evidence, or without the original site or VM identity,
  still needs operator inspection. Changing grants or adding the reader does not recover that evidence.
  See [CDs made before v0.19.0](#cds-made-before-v0190).
- **Legacy files:** inventory contents/references with a trusted operator, then act on an exact named file
  only. The journal cannot retrospectively prove whose six-character legacy name it was. Do not bulk
  delete, trust only this portal DB, use VMID absence, or touch another portal's CD.
- **Empty stub:** means payload removed, not physical file removed. Deletion needs optional write-token
  `Datastore.Allocate` on that seed store alone, preserving existing child roles. No global grant.
- **DB restore:** restore identity/journal/source together. Restored state must be reconciled with current
  PVE; a previous grace or terminal state is not permission to recreate/reuse the same filename.

### CDs made before v0.19.0

The journal records the UUID of a CD's VM and the size and `ctime` of its upload since v0.19.0, and the identity of a
standalone node too. A CD made before that has none of them, so the sync never starts its 24 hours, also if its server is
deleted after the upgrade. **It holds the customer's user-data, with password hashes and SSH keys, until you remove it.**
The status above lists it under `pending`, after the server's delete and a sync, with one of these reasons:

- `original seed VM identity is unavailable`
- `original seed ISO identity is unavailable; operator inspection required`
- `original cluster/storage identity was not available; operator inspection required` (a standalone node)

A CD made by v0.19.0 or later whose upload or site could not be read at that time has the last two reasons as well.
For each such entry:

1. Take the exact `volume`, for example `<store>:iso/pcseed-v1-<...>.iso`, and the `serverId`, which is the VM number.
2. As root on a node of that site, with every node online, look for the file name in all guest configs. They hold the
   pending changes and the snapshots too. The command must print nothing:

   ```sh
   grep -rlF 'pcseed-v1-<...>.iso' /etc/pve/nodes/
   ```

   If it prints a config, the CD is in use: keep it. Keep it also if you may still restore a backup of that VM, because the
   restored config can name the CD.
3. Remove this one file, on the entry's `node` if the store is not shared: `pvesm free '<volume>'`.
4. Record it in the portal's database with the `id` of the entry. The next sync then also removes the encrypted source of
   the deleted server:

   ```sql
   UPDATE "pveSeedArtifact" SET doc = jsonb_set(doc, '{state}', '"deleted"')
     WHERE id = '<id>' AND doc->>'volume' = '<volume>' AND doc->>'state' = 'cleanup-pending';
   ```

## Deferred, deliberately

No boot-time CD scrub, guest `cloud-init clean`, guest-file deletion, forced reboot, migration change or
metadata URL conversion. A guest agent authenticates transport but tenant root can fake cloud-init done;
arbitrary cloud-init boothooks/per-boot scripts have semantics beyond first boot. A future trusted-image
opt-in must measure same-iid metadata/network-only replacement, keep encrypted source for explicit rebuild,
and verify reboot/NIC/migration/rebuild behavior. CD sanitation cannot erase guest caches or backups.

Acceptance is separate from deployment: hermetic tests cover owned fallback, commit-before-upload,
crash/unknown outcomes, concurrent writers, foreign references, current/pending/snapshot storage aliases,
empty filtered/NoAccess/403/migration failures. A lab drill must use one **fresh** ordinary VM with nonsecret
sentinel/run-once counter and shared store; no existing stack, export or ACL changes. Prove static boot,
reboots, public-NIC reseed, shared migration, rebuild and delete; compare global references/artifacts
before and after. Existing unrelated and legacy CDs must remain untouched. No live drill is claimed here.
