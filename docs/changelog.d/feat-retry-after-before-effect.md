### Added

- **A busy site tells a client when to try again.** A network create, delete or subnet change that meets another
  network change now answers its `409` with `Retry-After: 5`. So does a security group create, a rule delete, and a
  rule add or edit with an address range, when it meets a busy firewall: the refused write was the first one. A rule
  add, edit or delete and a group delete that waited in vain for the provider's other security group changes carry it
  too. All were refused before anything changed, so the same request can be sent again after the wait. A `409` without
  `Retry-After` gives no such promise: network changes paused for a repair, and a group delete or a rule that names a
  group that met a busy firewall, where an earlier write of the same request may have gone through. The API level is
  now 2 (`pkg/httpx/response.go`, `internal/platform/project/cloud_network_pve.go`,
  `internal/platform/project/cloud_writes_pve.go`, `internal/cloud/pve/memberset.go`).
