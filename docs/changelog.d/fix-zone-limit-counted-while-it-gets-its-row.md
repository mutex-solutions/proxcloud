### Fixed

- **Two concurrent requests can no longer take the last DNS zone slot** (`internal/platform/project/cloud_zones.go`).
  After PowerDNS accepts a zone, the portal saves its row without waiting for a quota check. It clears the reservation
  under the project’s quota lock so a check that missed the new row still sees the reservation. If cleanup fails,
  the create still succeeds and the zone counts once.
