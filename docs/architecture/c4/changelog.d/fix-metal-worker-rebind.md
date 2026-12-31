## 2026-12-31: Metal worker binds again, pauses and leaves a lost cluster

**Why the intent is in the policy text:** Cluster API applies a resource of a ClusterResourceSet again only when the hash of its data changed, and it keeps that hash after the resource left the set. The policies carry the intent, so every binding has a new text and gets back what the detach before it deleted.

**Why a pause passes the hold:** the guard of the worker intent has one more narrow way, for `autoscaler.paused` alone. It changes neither the placement nor the ceiling that the hold was checked against. While a hold is open, the settling pass writes nothing else.

**Lost control plane:** the detach releases the hold after the fence and the removal of the chart value, on the word of the operator. The block of the cluster API in the port VM stays as after every detach.

**Diagrams updated:** component catalog (`c3-components.md`).
