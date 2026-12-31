# Vault: optional independent continuity and recovery fencing

An agreeing portal database and RustFS journal do not establish current access if
both could have rolled back. The standard recovery boundary is operator-controlled
isolation before making any changes to the recovery sets. Reopen only after
surviving history has been verified and reconciled, or after all affected owners
review and reissue access. This build does not implement that final cutover.

## Optional independent online anchor

The API can use a separate local ext4 or XFS filesystem as a monotonic witness.
It is off by default. This is a stronger alternative evidence source; the Vault
design does not require an online witness to carry out the offline recovery
procedure. Do not use a directory, container layer, a Proxmox disk in the same
restore group, a network filesystem, the portal database, or the RustFS backup
volume as the witness. A mount check and marker verify the requested device
interface, not that the operator has actually separated its rollback domain.

This implementation supports **one serving API process on the independently
attached filesystem**. It does not provide HA or shared-filesystem support.
Configure no alternative domain on other API replicas. Provide a dedicated
mount point owned by the API service user (mode `0700`). Independently create
`proxcloud-vault-continuity-v1` containing a 64-character random lowercase
hex domain ID (optionally followed by a newline), and an empty
`vault-serving.lock`. Both files are mode `0600`, owned by the API user, and
must never be replaced. Pin the same independently recorded ID and exact mount
path using `PROXCLOUD_VAULT_CONTINUITY_DOMAIN` and
`PROXCLOUD_VAULT_CONTINUITY_DIR`. Do not back up or restore this mount as part of
either rollback set. If the mount or marker is missing, **do not recreate it**.

For a provably fresh, private and isolated installation, an operator runs
`vault-continuity` once with `-confirm-fresh-isolated-site`, supplying the
independent `-dir`, `-domain`, `-installation`, `-cluster`, and `-seal` already
verified from the site. The program is in the `proxcloud-api` image; use the
image of the installed version (`PROXCLOUD_API_IMAGE`,
[how to read it](managed-object-storage.md#run-s3-meter)). On the host that has
the independent filesystem, with `DIR` its exact mount path:

```sh
DIR=/mnt/proxcloud-vault-continuity
mountpoint "$DIR" && findmnt -no SOURCE,FSTYPE "$DIR"   # must be a mount point, the independent device, ext4 or xfs
stat -c '%u %a %n' "$DIR" "$DIR"/proxcloud-vault-continuity-v1 "$DIR"/vault-serving.lock   # 10001 700, 10001 600, 10001 600
docker run --rm --network none --mount type=bind,source="$DIR",target="$DIR" \
  --entrypoint vault-continuity "$PROXCLOUD_API_IMAGE" -confirm-fresh-isolated-site \
  -dir "$DIR" -domain DOMAIN_ID -installation INSTALLATION_ID -cluster CLUSTER_ID -seal SEAL_ID
```

**Do the check on the host.** Inside a container every bind mount looks like a
filesystem of its own, so there the program cannot tell an ordinary directory
of the host's disk from the independent one. The program and the API run as
user 10001 of the image, which must own the mount. Where the API already has
the filesystem mounted, run the same program in its container instead:
`kubectl -n proxcloud exec deploy/proxcloud-api -c api -- vault-continuity ...`,
or `docker compose exec api vault-continuity ...`. The chart mounts it with
`api.extraVolumes` and `api.extraVolumeMounts` and takes the two variables in
`api.extraEnv`.

The command only preprovisions a one-time scope; it does
not initialize the Bao voter, issue credentials, create a journal, or expose a
provider. A partially prepared row or missing record at an existing site needs
investigation; a proposed replacement is not continuity evidence.

## Starting a recovery case

1. Isolate the old and target Bao workloads from customer traffic, freeze
   portal mutations and billing, and stop Vault jobs on every replica. Retain
   the old disks. **Do this before** restoring or modifying any rollback set.
2. Using the independently pinned mount and identity, run the tool with the
   same scope flags but specify `-fence-recovery-case` and a new operator-selected
   case UUID. Do not pass `-confirm-fresh-isolated-site`. If the independent
   write fails, keep everything isolated. The fenced head survives replacing the
   portal database or bucket. Fencing does not cancel an operation already in
   flight; physical traffic isolation and draining are still necessary.
3. Trusted lifecycle code can attach that exact independent fence to the portal
   case using `BeginVaultRecovery`. A later isolated POST is authorized only
   for that same case, verified source receipt and distinct target volume. After
   source verification, the independent mount records one dispatch, bound to
   the target volume UID and snapshot digests, before any POST. A lost reply,
   interruption or portal rollback does not make that permit available again;
   changing the target or source does not reset it. Older case records have
   unknown dispatch history and remain closed for operator review; they are
   not upgraded into permits. No force restore or automatic retry. Recovery
   comparison requires the actual independent high-water mark and a matching
   journal prefix, not merely a claimed untouched copy. A disagreement or
   unknown lineage requires owner review. An uncertain POST remains closed.
4. Even a verified restore leaves a closed case with the required next step.
   Do not clear the record or edit the independent anchor. A controller for
   generation rotation, old-login invalidation, grant/owner reconciliation,
   verification of audit and a new backup, and authorized cutover is still
   required. No public restore or reopen route ships in this slice.
