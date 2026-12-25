## 2026-12-25: The portal tells Kubernetes when a platform machine is off

**What changed**
- New component "Lost machines of a platform", `internal/platformlife/lostmachine.go`: a maintenance job that sets and takes away the
  taint `node.kubernetes.io/out-of-service` on `system` machines of the platform cluster. Until now only a run wrote there. It sets one only
  on a platform whose installed BOM has `evictAfterSeconds` on `proxmox-csi` (0.18.0 and later) and whose upgrade has finished.
- Platform BOM: a component can have `evictAfterSeconds` (`bom.go`, `render.go`: `evictAfter`). `cnpg`, `barman-cloud`,
  `proxmox-csi` and `mariadb-operator` have 30. The plan has a row of that name (`plan.go`).

**Why**
- Kubernetes leaves a volume with a lost machine until that is back, because it cannot tell off from cut off. Proxmox can. A shorter
  wait for the pod alone does not free its volume.
- The toleration is in the pods because the namespace's default cannot shorten it: `DefaultTolerationSeconds` runs before
  `PodTolerationRestriction`, which keeps the longer one.

**Diagrams updated:** c2-containers.md (row "Scheduler and durable workers"), c3-components.md (row "Lost machines of a platform").
