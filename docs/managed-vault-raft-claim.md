# Managed Vault: from a prepared Raft claim to an enrolled voter

The namespace preparation action creates **only** the private namespace. A
separate, operator-only `POST /api/v1/admin/platform/installations/{id}/vault/prepare-claim`
requests the pending PVC of each voter for a fresh installation: one, or three
with `replicas: 3` ([below](#three-voters)). It
requires an interactive operator with external-service management permission,
enabled platform and maintenance, audit, backup-space checks and an installed
Vault chart pin. No automatic caller, new chart pin or provider is added.

Supply the current installation `rev`, `operation` and `namespaceUid` from
the recorded namespace preparation, and `confirm` equal to
`PREPARE RAFT CLAIM <installation-id> <operation>`. These are selection
preconditions, not evidence of disk ownership. A `204` has **no body** and
means only that the Pending receipt and success audit committed. On `409` or
an uncertain result, inspect the protected phase; never blindly retry. No
real disk, active voter, customer access or initialized vault is implied.

| Protected phase | External effect and receipt |
| --- | --- |
| `namespace_prepared` | The original create operation and namespace UID are recorded. Re-read the namespace and operation labels, installed chart and backup-store headroom; reject active jobs, foreign claims/PVs, existing pods or an Argo application. Check candidate boot stores before recording the claim intent. |
| `creating_raft_claim` | Before any PVC POST, commit the operation, namespace, size and exact `std` StorageClass UID under the installation lock and existing seal generation. Recheck the namespace and the class. This phase is **not** retryable by discovery. |
| `raft_claim_pending` | The original 201 and independent GET agree on the UID, resource version, `raft-bao-<installation>-0` name, retention annotations, labels and Pending spec. The only permitted finalizer, if added, is `kubernetes.io/pvc-protection`. The success audit and final checkpoint share one database transaction. |

No claim may specify a volume, selector, clone, snapshot, alternate class
or scheduler-selected node at creation. No ownerReference can give another
workload permission to garbage-collect it. A lost reply, changed admission,
namespace replacement or failed checkpoint stops the operation. Do not
delete, adopt or recreate the PVC to clear that state: [abandon the
onboarding](#abandon-an-onboarding) instead. Kubernetes does not
offer a namespace-UID precondition for a namespaced POST; rechecking the
namespace catches changes but does not turn the call into an atomic bind.
Only a non-secret PVC, never a seal or credentials, is sent by this step.

**Pending is not an allocated disk.** Stock `std` uses Proxmox CSI, ext4,
`WaitForFirstConsumer` and PV reclaim policy `Delete`. The chart retains the
PVC on scale and deletion; deleting the PVC itself can still destroy a disk.
This step does not schedule Bao or a probe pod.

## Placement and room

Before recording the first seal and namespace intent, before the claim
intent, and again in the first `vault/continue` before it makes any key, the
portal checks the following under the installation lock:

- The saved `system` hosts match the current MachineDeployments on the seed,
  including workers that have not registered yet. Every registered system
  worker's `topology.kubernetes.io/zone` must name one of those hosts, even
  when the worker is not Ready. At least one must be Ready and schedulable.
- Using the installation's CAPI token, the portal reads the boot store on
  **each** of these hosts. Every store must be non-shared (`lvmthin`, `lvm`
  or `zfspool`) and fit the whole claim with at least 15% of its total
  capacity left free. Free space is not pooled or reserved.
- The internal object store has room for the backups.
- One Ready system machine (with three voters: one on each of three Proxmox
  hosts) has the CPU and memory left that the voter and its
  edge request (600m and 1280 MiB; the workload edge adds 100m and 128 MiB).

Both preparation steps also check that the live `std` StorageClass is the stock
one and puts disks on the saved boot store. A saved boot store that was not
applied stops the preparation.

Saving a host change does not move workers. If a check fails or the
observations are incomplete, the portal records no new intent. Before
namespace preparation, correct the settings or Apply the intended placement
and wait for the workers to converge. If the namespace is already prepared,
no PVC is sent and the receipt stays at `namespace_prepared`. A refused
`vault/continue` stays at `raft_claim_pending` and makes no key. The `409`
says when too little room is the cause.

**Recover an earlier unapplied host edit.** Only at `namespace_prepared`,
when the saved hosts differ from the live system MachineDeployments, use
`PUT /api/v1/admin/platform/installations/{id}` with the current `rev`,
`name` and `spec`. Restore `system.nodes` in `spec.clusters[0].nodeGroups`
to the deployed hosts. If needed, restore the fixed count to the live replica
count or the autoscale settings to their last applied values. Leave everything
else unchanged. Do not request data deletion, a price change or an Apply.
This save does not move workers, replace the seal or recreate the namespace.
After the checks pass, use the new revision and the **original** operation and
namespace UID for `prepare-claim`. This remedy cannot clear a claim intent;
[abandoning the onboarding](#abandon-an-onboarding) can.

## Start the voter

`POST /api/v1/admin/platform/installations/{id}/vault/continue` with
`{"operation": "<the ID that vault/prepare returned>"}` goes on from
`raft_claim_pending`. It needs an interactive operator, like the steps before
it. It goes as far as it can now and answers `{"phase": ..., "waiting": ...}`.
It does not wait for a machine: send the same request again until the phase is
`awaiting_custody`. `waiting` says what it looks for, with what Argo CD and the
scheduler report. A `409` says what does not match; nothing is recorded then, and the same
request may be sent again after the cause is removed.

| Phase | What the call does in it |
| --- | --- |
| `raft_claim_pending` | Check the namespace, that Argo CD has no Vault application, the placement and room above and that the cluster admits the voter's pod. Make the keys, certificates and logins once and store them encrypted. |
| `starting_voter` | Create the Secrets for the seal, the voter, the edge and the first start, or confirm that the ones there are ours byte for byte. Apply only the Vault application; no platform run starts. |
| `verifying_voter` | Check the disk (below), read the cluster ID, wait until the first start has written its control data and record the workload. |
| `removing_bootstrap` | Render without the first-start file, delete its Secret, restart the voter once and check that it is the same cluster. Record the component. |
| `joining_voters` | Only with [three voters](#three-voters): start the second and the third voter, one after the other. |
| `running` | Check that the internal object store has no user `pc-vault-write-<installation>` or `pc-vault-read-<installation>` yet. A `409` names the one that is there; nothing was changed then. |
| `enrolling` | [Enroll the voter](#enroll-the-voter): store the portal's login, make the backup bucket and write the first journal record. |
| `awaiting_custody` | Nothing more to do here. Settings can be saved and an Apply can start again. The operator [takes the recovery kit](managed-vault.md#take-the-recovery-kit) next. The Vault is not published and takes no customers yet. |

An interrupted call resumes: it makes no second claim and no new keys.

The control data is the last thing that the first start writes. Until it can be
read and its Transit key works, the call answers `waiting` and does not restart
the voter: OpenBao does not open a disk again on which its first start was cut
off. If this lasts for minutes, look at the voter's log.

If a build from before the recovery login made the keys of an onboarding, the
answer is a `409` that says so, and the call creates nothing. A Vault with those
keys could never be restored, and the portal does not replace them.

## Enroll the voter

Every step uses the material that was made and sealed in `raft_claim_pending`,
so a repeat after a lost answer changes nothing:

1. The portal's TLS identity and its provisioner login are stored encrypted,
   bound to the recorded voter and disk.
2. The internal object store gets the versioned bucket
   `pc-vault-snapshots-<installation>` and two users: one can only write, one can
   only read. The store's root key is used for this step and not kept with them.
3. The call waits here until the
   [independent continuity storage](vault-continuity.md#first-enrollment-only) is
   open and has a scope for this voter. `waiting` names the installation, cluster
   and seal IDs that the `vault-continuity` program takes. The portal never makes
   that scope itself.
4. The evidence login reads the audit device of the voter. Then the first record
   of the revocation journal is written with the write user, read back with the
   read user, and confirmed in the continuity storage. This happens once.

The commit that ends the phase also removes the used logins, store keys and
certificates from the sealed set. What stays is the break-glass login for the
recovery kit and what recovery and
[certificate renewal](managed-vault.md#private-certificates) need.

## Why the disk is taken for new

Kubernetes, not the portal, gets the storage driver's answers, so the portal
reads the volume back. These facts together replace the driver's answers:

1. The claim UID is from the portal's own `201`. The volume must be
   `pvc-<claim UID>`, name that UID in its `claimRef`, and sit on the disk
   `vm-9999-pvc-<claim UID>` in the boot storage on a node with a system
   machine. Neither can be older than the claim.
2. The voter accepts the login that was generated for this onboarding. OpenBao
   creates it only from the first-start file, and it skips that file on a disk
   that was used before. The seal key is new too, so an older Vault on the disk
   would not even open.

If one of them fails, no workload is recorded and the disk is left as it is.
After the restart another cluster ID also stops the onboarding.

A boot store that nodes share and a restore on a new disk do not go this way.

## Three voters

`"replicas": 3` in `vault/prepare` is only for a new installation, on three
system hosts at the group's floor. A one-voter installation is never converted,
and three voters are never reduced to one.

- `prepare-claim` makes three claims and records the UID and version of each
  answer. They are named `raft-bao-<installation>-ha-<set>-<n>`, where `<set>`
  is `bao-<installation>`, `bao-<installation>-peer-1` or
  `bao-<installation>-peer-2` and `<n>` is 0, 1 or 2. If one of the three is
  uncertain, the phase stays `creating_raft_claim`.
- `vault/continue` makes a certificate for each voter and starts the first one
  as described above. In the phase `joining_voters` it starts the second and then
  the third. Send the same request until the phase is `awaiting_custody`.
- Before a voter starts, its disk must exist. The portal picks a Ready system
  machine with 500m CPU and 1 GiB of memory left, on a Proxmox host without a
  voter, and names it in the recorded claim, as the scheduler does. Then it
  checks that the claim is the recorded one, that the disk is the one made for
  that claim and that no other voter is on its Proxmox host. Only then the voter
  is rendered, so it never starts on another disk.
- A voter is recorded, and the next one started, only when all of this is true:
  its pod has been ready, so unsealed, for 30 seconds; the active voter has the
  recorded cluster ID, counts the new one as a voter, hears from it and says that
  it follows the log; and it is on a machine of its own. The voters before it must
  be healthy too.
- While one of these is missing, the phase stays `joining_voters` and `waiting`
  names the voter and the reason. A `409` means that waiting does not help, for
  example another cluster ID or two voters on one host. Two voters need each
  other: if one of them stops in this phase, Vault does not answer until it is back.
- Until the third voter is recorded, such a Vault takes no logins and cannot be
  published, and the platform saves no settings and starts no Apply.
- The disks of the voters must be on three different Proxmox hosts. The chart
  keeps the voters apart by the node label `topology.kubernetes.io/zone`. The
  workload record, the stored logins and the site evidence name all three.
- A snapshot records the three voters and which of them was active. A
  [restore](managed-vault-recovery-fence.md#three-voters) puts it into one new
  voter, and two more join that one.
- The `system` group must keep three machines on three Proxmox hosts, also as the
  autoscaler's minimum, and one on each host that has a voter's disk. A change
  that breaks this is refused.
- [Restart the voters](managed-vault.md#three-voters) after an Apply with a new
  Vault chart.

## Abandon an onboarding

Until the voter runs, the portal refuses every settings change and **Apply** of
the installation. If an onboarding cannot go on, for example
because an answer was lost at `creating_namespace` or `creating_raft_claim`,
take it back with
`POST /api/v1/admin/platform/installations/{id}/vault/abandon` and
`{"rev": <current rev>, "confirm": "ABANDON VAULT <installation-id>"}`. It works
from every phase and needs an interactive operator, like the other steps.

**It deletes the Vault and its disk.** So it is refused for good once a provider
was published, a project has a Vault binding, the journal has more than its
first entry, or a recovery was started: that Vault can hold customer data.

Each call goes as far as it can and answers `{"phase": ..., "waiting": ...}`.
Send the same request again until the phase is `abandoned`. From the phase
`abandoning` on, the onboarding cannot continue or be published.

With three voters all three claims and disks go the same way.

1. Read the Argo CD application, the namespace `vault` with its objects, and
   every volume of the platform cluster. Whatever this onboarding did not make
   stops the action before anything is deleted: a namespace or claim with
   another UID, a volume on another disk, an object without the operation label
   or the installation's name, a Secret that you put there. The `409` names it.
   Look at it, delete it yourself if it is not needed, and send the request again.
2. Delete the application, then the namespace, each only with the UID that was
   checked. The recorded claim and its disk go with the namespace.
3. Wait until the namespace and the volume are gone and Proxmox no longer lists
   the disk `vm-9999-pvc-<claim UID>`.
4. Remove the two backup users of this Vault from the internal object store. A
   new onboarding makes them again with new passwords.
5. Clear the Vault settings, seal and records in one commit. The installation
   can be changed again, and `vault/prepare` can start a new onboarding.

A claim whose `201` was lost is deleted only while it is exactly the claim that
was sent, is Pending without a node or a volume, and no voter was started: then
no disk exists. In any other state it stops the action.

The snapshot bucket stays, with the journal under the old cluster ID, and the
portal keeps its record of that journal's head. An independent continuity scope
is not changed either. If you had already prepared one for this installation,
a new onboarding needs [another one](vault-continuity.md#after-an-abandoned-onboarding).
