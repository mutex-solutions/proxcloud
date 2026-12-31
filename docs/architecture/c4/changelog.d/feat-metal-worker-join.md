## 2026-12-31: Metal worker join

A bound machine joins with a bootstrap identity of its own, and the portal is the only one that approves its certificate request. The ledger row gets the token's public ID, its end and its deletion, the UID of the one chosen request, and the reason that the operator reads.

**Why a group of its own:** the group that kubeadm and Cluster API use is bound to the automatic approval. The new group is not, so its requests stay pending. The portal asks the cluster before it issues a token whether it would approve them all the same.

**Order of writes:** the token is recorded before the cluster gets it, and the request is chosen in the ledger before it is approved. A portal that stops in between leaves no unknown token and never approves a second request.

**Why a timeout has two results:** without an approved request the machine is bound and not joined, as before the script. With one, or when the cluster cannot prove that there was none, the hold goes to `leaving` and keeps every fence. It does not go back to `planned`: the policy and the network rules of the binding are still there. The join is followed, and no other token is issued, until this result is stored.

**With the detach:** the passes over the join and the detach of a machine share one lock, so no token reaches the cluster after the detach has taken it back. A join that ended in `leaving` waits for the operator's detach. The release sets `access_until` to the latest end of a renewed certificate, and the API address stays blocked until then.

**Boundary:** renewed certificates are approved by the cluster itself, as for VM workers.

**Diagrams updated:** component catalog (`c3-components.md`).
