# Managed Vault: what a prepared Raft claim proves

The namespace preparation action creates **only** the private namespace. A
separate lifecycle method, `Store.PrepareVaultRaftClaim`, can now record and
create the pending ordinal-zero PVC for a fresh one-voter installation. There
is no operator route or automatic caller for this method. No Helm chart,
release pin, provider registration or existing workload is changed.

| Protected phase | External effect and receipt |
| --- | --- |
| `namespace_prepared` | The original create operation and namespace UID are recorded. Re-read the namespace and operation labels, installed chart and backup-store headroom; reject active jobs, foreign claims/PVs, existing pods or an Argo application. |
| `creating_raft_claim` | Before any PVC POST, commit the operation, namespace, size and exact `std` StorageClass UID under the installation lock and existing seal generation. Recheck the namespace and class. This phase is **not** retryable by discovery. |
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
