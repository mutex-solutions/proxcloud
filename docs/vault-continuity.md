# Vault: independent continuity and recovery fencing

An agreeing portal database and RustFS journal do not establish current access if
both could have rolled back. The standard recovery boundary is operator-controlled
isolation before making any changes to the recovery sets. Reopen only after
surviving history has been verified and reconciled, or after all affected owners
review and reissue access. The
[recovery procedure](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk)
does this work.

## Independent online anchor

Vault admission in this build requires a separate local ext4 or XFS filesystem
as a witness. With either setting missing, Vault stays closed; the rest of the
portal can still run. Without an independent head, a joint rollback of the
portal and bucket to matching older copies can hide later revocations. Never
use a directory, container layer, a Proxmox disk in the same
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

On Kubernetes, configure the portal chart with a single API replica pinned
by `api.nodeSelector["kubernetes.io/hostname"]` to the node with the independent
disk. Set `api.vaultContinuity.hostPath` to its existing mount point and
`api.vaultContinuity.domain` to the independently recorded ID. The chart uses
a `hostPath` to preserve the marker and lock modes even with native TLS
`fsGroup` enabled. Its init container fixes the mount root to `10001:10001`
and `0700` only if the existing marker matches. It never creates or changes
files on that disk. If the API logs that continuity storage is unavailable,
read the log of the init container `vault-continuity-permissions` first: it
says when the marker is missing or does not match. Pod admission must allow
that host mount and the permissions init container. During a rolling update the replacement API
retries the serving lock every ten seconds until the previous process exits.
It cannot serve Vault until it holds that lock.

With the installer, set the three values in the site's `group_vars` and run
`make upgrade`. `node` is the management server with the disk, as
`k3s kubectl get nodes` names it. The portal then runs on that server only. In
split mode with three management servers it must be the first one, and
`mgmt.ha: on` is refused.

```yaml
proxcloud:
  vault_continuity:
    host_path: /mnt/proxcloud-vault-continuity
    domain: "<the recorded 64-character ID>"
    node: mgmt-1
```

On Docker Compose, set `VAULT_CONTINUITY_DIR` to the exact host mount point
and `VAULT_CONTINUITY_DOMAIN` to the independently recorded ID in `.env`.
Append `:compose.vault.yaml` to its existing `COMPOSE_FILE` value, then rerun
`./proxcloud-up.sh install`. Set the mount and file owners and modes on the
host before restarting the API. Compose does not create a missing bind source.
See the [Compose guide](../deploy/compose/README.md#managed-vault) for the
optional native listener.

On both, the API sees `/var/lib/proxcloud/vault-continuity`. Enable managed
services and use an API image that supports Vault. Do not downgrade a portal
with recorded Vault state to a release without its access gate. On Kubernetes,
this includes changing `api.image.tag`, running `helm rollback`, or rerunning
an older installer. With `api.vaultContinuity` set, the chart refuses an
API image of a release below v0.20.0 (`api.image.tag`, else the chart's
`appVersion`); it cannot check a `helm rollback` or a `dev-<sha>` tag.

## First enrollment only

After the private voter identity is recorded and **before** journal genesis,
`vault/continue` stops in the phase `enrolling` and answers with the three IDs
that this step needs ([Enroll the voter](managed-vault-raft-claim.md#enroll-the-voter)).
Send the same request again when the scope exists. To compare them,
read `GET /api/v1/admin/platform/installations/{id}` with service read
permission. Use `data.id`, `data.status.vault.workload.clusterId` and
`data.status.vault.sealId` as the installation, cluster and seal generation
IDs. These are identifiers, not key material. A pending PVC is not a voter.
If any identifier is missing, stop. Verify all three independently and confirm
this is a fresh, isolated site with no prior history.

The program is in the `proxcloud-api` image; use the image of the installed
version (`PROXCLOUD_API_IMAGE`,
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
or `docker compose exec api vault-continuity ...`, with
`-dir /var/lib/proxcloud/vault-continuity`.

This prepares one scope. It does not initialize the voter, issue credentials,
create a journal or expose a provider. Never repeat it to repair lost or
partial state, or after recovery. Investigate the original storage instead.

## After an abandoned onboarding

[Abandoning an onboarding](managed-vault-raft-claim.md#abandon-an-onboarding)
does not touch this mount, and neither does the
[Remove of a platform](managed-vault.md#remove-a-platform-that-has-a-vault). If no scope was prepared for the installation yet,
keep the mount and the domain. If one was, it names the old cluster and seal,
and the program refuses to replace it. Before you prepare the scope of the new
onboarding, provide a new empty independent filesystem with its own marker, lock
file and domain ID as [above](#independent-online-anchor), and point the API at
it. Keep the old one. Do not delete or edit the old scope to reuse the domain.

## Backups during normal operation

Maintenance schedules a snapshot one 15-minute scan before the six-hour
warning. With an earlier verified copy, reads and existing logins can continue
during a transfer, after a failure and past the twelve-hour critical threshold.
A warning (including a failed or interrupted transfer) stops new enables and
data growth. Publication also waits for any active transfer. Reads still need
current custody, workload and audit checks, the exact journal and independent
head, and the recorded snapshot version. A recovery case closes admission.

If a capture times out before its version is recorded, expiry aborts uploads
and removes unverified object versions at that capture's exact reserved key.
The last verified copy and objects at any other key stay untouched.

Reads of the same or of different projects run side by side. The workload, audit
device, bucket and native edge are checked once for all reads and again every 15
to 30 seconds while there are reads. A fault of one of these can therefore take
up to 30 seconds to stop reads. The protected record and the independent head
are compared before and after every read, so a recovery case or a changed login
applies at once. Every write, login change and publication runs the full check.

## Interrupted application login changes

If an application login change stops before its journal entry is committed, the region stays closed. The scheduled Vault maintenance pass resumes only the saved create or revoke intent. It writes nothing to the journal unless the independent head equals the saved head. If the independent head already names the saved change, it only reads the journal. It then blocks the matching login before committing the portal head. It never issues a replacement credential. A disagreement about the login, namespace or history keeps access closed. Do not reset the anchor or clear the pending row.

The `vaultRevocations` job retries blocked sessions and logins every minute, independently of snapshots. It tries the least recently attempted rows first. Portal expiry alone does not discard a blocked accessor: cleanup needs confirmation from OpenBao or proof that the token has reached its hard lifetime.

If issuing a login stops before the portal saved its role ID and accessor, the credential was never shown. Maintenance blocks that login, then looks up its role and policy by their unique name. It removes them only if the settings and policy match exactly, and reports the login as revoked only after both are gone.

A newly issued login stays blocked until the final authorization checks and success audit pass. If they fail, the portal uses the same cleanup as for an explicit revoke. It can finish removing a matching policy after a lost role deletion response only if it recorded ownership before deleting the role. Retrying these steps cannot reopen a restore case.

## Interrupted removals

Removing a project's Vault writes a `delete_namespace` entry with the generation of its namespace path. If the portal stops before the entry is committed, the region stays closed and the scheduled Vault maintenance pass resumes it in the same way. The entry only allows the deletion: the namespace is deleted afterwards, by the `vaultRemovals` job, while other projects keep working. The row in `vault_removals` keeps the path, the ID and the inventory of each removed namespace. A snapshot from before the removal can bring such a namespace back into OpenBao, but no project can reach it. A cutover does not delete it either: compare the restored namespaces with these rows if you need the space.

The job logs `vault: removal not finished, retrying` when it cannot go on. `namespace not verified before its deletion` means that OpenBao does not have the recorded namespace, or has another one at its path. Nothing is deleted then. Find out why before you change any row.

## Starting a recovery case

The [recovery procedure](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk)
opens the case from the portal, which records it on this filesystem before it
closes Vault in its own database. The recorded head survives a replaced portal
database or bucket. Only the portal clears a case here, as the last check of a
finished restore or of an
[abandoned case](managed-vault-recovery-fence.md#abandon-a-case). This program
cannot.

**When you put back the portal database or the bucket, fence first.** A portal
that starts from an older database does not know that it should be closed.
Before you start it, isolate Vault from customers and run the program with the
same scope flags, without `-confirm-fresh-isolated-site`, and with
`-fence-recovery-case` and a new UUID. If that write fails, keep everything
isolated. The portal takes this case over when you open the recovery. Fencing
does not cancel an operation that is already running.

**One case, one restore.** Right before the snapshot is sent, this filesystem
records the attempt with the new volume's UID and the digests of the snapshot.
A lost reply, a restart or a portal database that is put back does not give the
attempt back, and the portal never sends the snapshot again for that case. Cases
from a version that did not record attempts count as used.

If the attempt was used and the snapshot is not on the new disk, or if you want
another snapshot, decide it here. Read `data.caseId` with
`GET .../vault/recovery`, then replace that case with a new UUID:

```sh
vault-continuity -dir "$DIR" -domain DOMAIN_ID -installation INSTALLATION_ID -cluster CLUSTER_ID -seal SEAL_ID \
  -replace-recovery-case OLD_CASE_ID -fence-recovery-case NEW_CASE_ID
```

Then open the recovery again. The new case uses the next new disk and keeps the
earlier ones. The scope stays closed and its head does not change. Do not edit
the files by hand.
