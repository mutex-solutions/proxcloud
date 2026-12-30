### Added

- Proxmox server deletion accepts `ifNoBackups=true`. It refuses deletion if the server has backups or the
  configured store cannot be checked. The guarded request never purges archives. Without this option, deletion
  is unchanged. Confirm that all API replicas support it before use: older replicas can ignore the option
  (`internal/cloud/pve/backup.go`, `internal/platform/project/cloud_writes.go`, `docs/pve-server-backup-guard.md`).
