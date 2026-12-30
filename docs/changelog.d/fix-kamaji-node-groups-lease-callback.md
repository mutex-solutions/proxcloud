### Fixed

- Managed Kubernetes node group edits stop placement and do not start new GPU grants, provider marks or an Application
  apply after losing the Application lock. Grants and marks already sent may have landed and are not undone.
  (`internal/platform/project/cloud_kamaji.go`, `internal/cloud/kamaji/service.go`, `internal/cloud/pve/access.go`)
