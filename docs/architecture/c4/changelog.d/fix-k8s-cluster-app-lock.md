## 2026-12-06: PR #738 one lock per cluster for the changes of its Application (refs #721)

**What changed:** no container or component. `kamaji.Service` gets a field `AppLock` (`lock.ShedLock.Hold`, wired in
`cmd/api` through `project.KamajiFactory`; nil in tools and tests: no lock). `PatchClusterApp`, the one path of every
change of a cluster's Application, takes the lock `k8s-app-<provider id>-<cluster id>` before it reads the
Application and releases it after the write; `pruneMachineDeployments` takes it before it lists the
MachineDeployments and releases it after the deletes. `HoldApp` takes the same lock for an action that writes before
its change of the Application: the operator's load balancer controller enable and switch to the CSI gateway hold it
from their start, before the credential, the Secrets and the disk rows they write, and their own `PatchClusterApp`
takes it no second time. A change waits 30 s and then answers 409; the later pass
(`pruneReplaced`, run by the services sync and the read of a project's clusters) does not wait. The relation of the API
to PostgreSQL gains one more lock row per cluster in `shedLock`. The row of Managed Kubernetes
([c3-components.md](c3-components.md)) says so.

**Why:** each change read the Application and wrote all of it back with no check, and only node group edits and
upgrades waited for each other (the placement lock): two changes that crossed lost one of them, and the later pass
could delete a MachineDeployment that an edit put back between its read and its delete.

**Files:** `internal/cloud/kamaji/service.go`, `internal/platform/project/cloud_kamaji_create.go`,
`internal/platform/project/cloud_lb_cluster_pve.go`, `internal/platform/project/cloud_kamaji_csimigrate.go`,
`cmd/api/main.go`, `docs/managed-k8s.md`, `docs/api.md`.
