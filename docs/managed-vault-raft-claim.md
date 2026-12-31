# Managed Vault: what a prepared Raft claim proves

The namespace preparation action creates **only** the private namespace. A
separate, operator-only `POST /api/v1/admin/platform/installations/{id}/vault/prepare-claim`
requests the pending ordinal-zero PVC for a fresh one-voter installation. It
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
| `namespace_prepared` | The original create operation and namespace UID are recorded. Re-read the namespace and operation labels, installed chart and backup-store headroom; reject active jobs, foreign claims/PVs, existing pods or an Argo application. |
| `creating_raft_claim` | Before any PVC POST, commit the operation, namespace, size and exact `std` StorageClass UID under the installation lock and existing seal generation. Recheck the namespace, the class and the boot-store headroom: read with the installation's own CAPI token, every candidate system node must hold the whole size on its own boot store with the 15% reserve kept free; a shared or non-local boot store, an empty candidate set or unreadable evidence refuses the claim. This phase is **not** retryable by discovery. |
| `raft_claim_pending` | The original 201 and independent GET agree on the UID, resource version, `raft-bao-<installation>-0` name, retention annotations, labels and Pending spec. The only permitted finalizer, if added, is `kubernetes.io/pvc-protection`. The success audit and final checkpoint share one database transaction. |

No claim may specify a volume, selector, clone, snapshot, alternate class
or scheduler-selected node at creation. No ownerReference can give another
workload permission to garbage-collect it. A lost reply, changed admission,
namespace replacement or failed checkpoint stops the operation. Do not
delete, adopt or recreate the PVC to clear that state. Kubernetes does not
offer a namespace-UID precondition for a namespaced POST; rechecking the
namespace catches changes but does not turn the call into an atomic bind.
Only a non-secret PVC, never a seal or credentials, is sent by this step.

**Pending is not an allocated disk.** Stock `std` uses Proxmox CSI, ext4,
`WaitForFirstConsumer` and PV reclaim policy `Delete`. The chart retains the
PVC on scale and deletion; deleting the PVC itself can still destroy a disk.
This phase does not schedule Bao or a probe pod, force an early binding,
patch a selected node, or claim physical Raft capacity. The separate
onboarding headroom check measures backup storage, not Raft disk space.

The create step measures that headroom once, read-only, before its intent:
every candidate system node's boot store is checked against the claim size
with the 15% reserve kept free, through the installation's own CAPI token and
the site's current storage definitions. A candidate that cannot hold the
claim, a shared or non-local boot store, an empty candidate set or any unreadable
observation refuses the claim before any state changes. The measurement is of
candidate placements only: it is not the actual placement — the class still
waits for a consumer — not a reservation against another writer, and not
ownership of any disk.

Before allowing a consumer, prove independent PVE headroom (including the
15% reserve), admission and the exact isolated system placement. Before
allowing **bootstrap**, establish fresh backing media and obtain original
CSI allocation and PV-create acknowledgements under the same enrollment,
not by reading a PV and copying its fields into a receipt. `vaultDiskBirth`
is a **read-only comparator**, not a recorder: it cross-checks these inputs
with the recorded operation, seal, namespace/class/claim identities, PV UID,
local CSI handle and topology, RWO filesystem mode and byte capacity.
The stock provisioner does not deliver those acknowledgements here. No
method promotes a Pending or discovered Bound PVC into `VaultWorkload`.
Shared storage, unknown media, lost provenance, restore and HA remain closed.

The existing `internal/cloud/csigw` gateway is **not** a witness for this
claim. It tracks PVE volumes and tasks for tenant clusters, not the platform
workload cluster's stock CSI `CreateVolume` result or the Kubernetes PV
creation response. Its ownership rows do not bind the Vault namespace UID,
enrollment, seal and PV UID. Reading a Bound PV, matching a PVE filename,
or finding a gateway task cannot fill that gap. A future writer needs an
explicit integration at the provisioning and PV-creation boundary, with
durable acknowledgements under this enrollment; no such path is wired here.
