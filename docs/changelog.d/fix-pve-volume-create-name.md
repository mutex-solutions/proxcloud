### Fixed

- Proxmox VE volume creation now applies the requested name only to the originally selected volume record, preserving
  refreshed size and storage profile data and leaving any replacement at the same storage location untouched. If the
  original record disappears, the create response can still acknowledge the original volume ID, but does not confirm
  that the requested name was saved. Retries with the same idempotency key stay tied to the original ID and do not
  create another volume (`internal/cloud/volume_name.go`, `internal/platform/project/cloud_writes_pve.go`).
