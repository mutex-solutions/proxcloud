### Fixed

- **Kubernetes: a project cluster list no longer starts a fresh provider reconcile on every poll** (refs #721, #678,
  `internal/platform/project/cloud_kamaji_refresh.go`). Each project/provider is refreshed at most once while a list
  refresh is running and for two seconds after it ends, answering cached rows meanwhile; a failed pass is retried
  after the interval. A detail GET and action refreshes stay unthrottled (and a detail GET now refreshes only its
  cluster's provider). A successful create or mutating action clears the cooldown so the next list shows the change at
  once; rejected and read-only actions leave it. No row selection, auth, disabled-provider or billing rule changes.
