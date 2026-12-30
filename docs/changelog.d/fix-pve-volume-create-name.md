### Fixed

- Proxmox VE volume creation now applies the requested name only to the originally selected volume record, preserving
  refreshed size and storage profile data and leaving any replacement at the same storage location untouched. If the
  original record disappears, the create response can still acknowledge the original volume ID, but does not confirm
  that the requested name was saved. While the completed idempotency receipt for that ID is retained and unexpired,
  a matching retry does not create another volume; if the original record is gone, it returns HTTP 409
  (`internal/cloud/volume_name.go`, `internal/platform/project/cloud_writes_pve.go`).
