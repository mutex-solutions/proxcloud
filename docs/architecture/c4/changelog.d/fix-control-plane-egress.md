## 2026-12-31: Egress fence of hosted control planes and installer databases

**What changed:** The portal writes the NetworkPolicy `proxcloud-control-plane-egress` into each `pc-*` namespace, when it ensures the namespace and at every provider sync (`internal/cloud/kamaji/fence.go`). It selects the Kamaji control plane pods and allows their data store, kube-dns, the API servers of the namespace, the portal's sign-in service at a private address, and public IPv4 without the operator's blocked ranges. The page of the Kubernetes provider has a note when it is missing.

The databases of an installer's site get the fence they could have before by hand: `config.database.egressFence` takes the value `"public"` (`internal/cloud/dbaas/fence.go`), which stage 60 sets. It adds public IPv4 and the operator's backup store to the CiliumNetworkPolicy `proxcloud-default-egress`, and the provider sync writes that policy into projects that exist.

**Why:** The administrator of a cluster decides where its API server connects to, and that server is a pod of the platform. The policy is the portal's and not the cluster chart's, so that it reaches every cluster at once, without a chart change or a restart.

**C4 updated:** `c2-containers.md`, `c3-components.md`. No new service, table or API level.
