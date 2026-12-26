### Fixed

- **Server backups on a site with several Proxmox providers** (`internal/cloud/pve/backup.go`): two clusters can use
  the same VM number. A server now lists, restores and deletes a backup from before v0.17.1 only if the machine UUID
  in the archive matches its own. The log names archives that cannot be checked. With one provider nothing changes.
- **SSH keys work across providers** (`internal/platform/project/cloud_writes_pve.go`). The local key wins when a
  name exists on several providers. Without a local key, saving updates identical copies together. If their contents
  differ, the API returns `409` with both fingerprints.
- **Retrying a create with a different provider returns `422`** (`internal/platform/project/cloud_idempotency.go`).
  An `Idempotency-Key` recorded before the upgrade still replays the original result for the same request body.
