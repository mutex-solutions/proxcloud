### Fixed

- **A server snapshot or protection that ends between two hourly charges is billed for the hour it started in**
  (#1126, refs #1109, `internal/cloud/server_addons.go`, `internal/cloud/repo.go`, `internal/cloud/inventory_repo.go`,
  `internal/cloud/billingresource/server.go`, `internal/cloud/billingresource/billingresource.go`,
  `internal/cloud/pve/{snapshot,protect,syncprovider}.go`, `internal/platform/project/cloud_writes_pve.go`). Both are
  part of the server's row, so removing one also removed what it still owed. It is now archived when the row loses it,
  as a deleted volume is, and billed once; the last started hour of one that was charged before is billed too. A read
  of Proxmox that fails no longer drops them from the row. Recording starts with the upgrade: earlier bills and
  already rated periods stay as they are.
