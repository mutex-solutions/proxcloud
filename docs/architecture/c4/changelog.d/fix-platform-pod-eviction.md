## 2026-12-27: replace more platform pods after a machine is lost (#1339)

**What changed**
- The workload BOM sets `evictAfterSeconds: 30` for the Cilium operator, cert-manager, the ArgoCD servers and cache, and the Kamaji controller. `internal/platformlife/render.go` sets the two `NoExecute` tolerations on those Deployments only. The upgrade plan reports the rollout and checks the CPU of the Kamaji machines.

**Why**
- Kubernetes can replace these pods without waiting for a volume. An eviction does not free an attached disk, so the stores and the registry keep their existing checks in `lostmachine.go`.
