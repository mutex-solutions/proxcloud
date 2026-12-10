### Fixed

- **Functions: an idle-stopped function shows no instance** (#827, refs #662,
  `internal/platform/project/cloud_function.go`). Right after the idle rule stopped a function, a read answered
  `READY` with `instances: 1`, the count the cluster keeps while the instance stops, though the record already held
  0. A function whose record is at zero and that has no rollout in progress now shows `IDLE` with `instances: 0`, as
  a suspended one already did. A rollout keeps the cluster's count.
