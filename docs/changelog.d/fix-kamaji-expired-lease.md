### Fixed

- Managed Kubernetes edits and background reconciliation now stop before sending stale cluster settings or deleting more
  worker deployments if the portal loses the cluster lock. (`internal/cloud/kamaji/service.go`,
  `internal/cloud/kamaji/syncprovider.go`)
