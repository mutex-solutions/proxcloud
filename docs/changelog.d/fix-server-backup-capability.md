### Fixed

- **Server backups:** the console disables Create backup when the configured store cannot take new archives (#1123),
  keeps existing backups reachable, and setup status warns the operator about the store
  (`internal/cloud/pve/`, `internal/platform/project/`, `internal/platform/admin/setupstatus.go`, `web/client/`).
