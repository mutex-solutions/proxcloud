## 2026-12-31: Metal worker binding

A planning hold can become a binding: the ledger row gets a state (`planned`, `joining`, `active`, `leaving`, `released`), the node name, the node UID and the cluster API address. Every state but `released` keeps the fences of a hold. The operator's bind call is repeatable and makes the policy before any credential exists.

**Why two owners of the policy:** what runs where is part of the cluster chart (`metalWorker`), so a sync or an update keeps it. Who may talk to whom belongs to the binding: firewall rules marked with the lease in the cluster's security group and on the machine's port VM. They can be removed by the lease ID alone, also when the cluster no longer answers.

**Why a label on the VMs:** the selectors name the VM workers instead of excluding the machine. The label is under `node-restriction.kubernetes.io/`, which a kubelet cannot give itself, and it does not depend on node groups or on the autoscaler.

**Read back from the tenant cluster:** the network opens only after the node labels, the DaemonSets, the announcement and the admission policies are seen in the tenant cluster. The policies are tried with dry-run requests.

**Boundary:** no bootstrap credential, no node and no detach.

**Diagrams updated:** component catalog (`c3-components.md`).
