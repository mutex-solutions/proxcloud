### Added

- Operators can check, enable and drain network peering at each Proxmox location. Peering starts off. Live peerings block changes to the tenant pool, isolation or default zone and prevent provider deletion. Before rolling back after using peering, drain every location and wait for each to report `drained: true`.
