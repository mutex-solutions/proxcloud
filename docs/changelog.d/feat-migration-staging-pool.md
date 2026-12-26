### Added

- **The calls that build a server which comes from VMware** (`internal/cloud/pve/staging.go`): the portal makes it in a staging pool of its own,
  copies one disk at a time for each store, and hands it to the project last. While it is in that pool, no other action of the portal
  changes it or moves it to another node. Nothing uses these calls yet, and an update changes nothing on a site.
