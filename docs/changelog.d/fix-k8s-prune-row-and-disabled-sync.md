### Fixed

- **Kubernetes: the row written by a prune pass no longer counts the MachineDeployment it just deleted**
  (refs #721, #714, `internal/cloud/kamaji/syncprovider.go`, `service.go`). The later pass deletes a kept node group's
  machine deployment once its replacements are ready; the row built in that same pass was still computed from the
  pre-delete list, so its replica counts included the deleted object until the next sync or read.
- **Kubernetes clusters of a disabled project or of a location whose `kubernetes` toggle is off are reconciled by the
  services sync** (refs #721, #714, `internal/cloud/syncjob/job.go`, `internal/platform/project/repo.go`). Those
  clusters keep running, so a cluster deleted on the management cluster archived its row and an obsolete
  MachineDeployment was deleted only on a tenant read. The sync now reconciles this leg for them: on a disabled project
  only rows that already exist are listed, so no row is inserted and no autoscale or announcer value is written while
  the project is suspended. Other provider kinds and disabled providers are unchanged.
