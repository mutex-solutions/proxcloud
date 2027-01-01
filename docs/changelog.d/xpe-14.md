### Added

- Add a read-only address conflict check for Proxmox peering between locations. It checks both directions against live subnets, infrastructure and public addresses, and reports incomplete inventory without changing the peer fence.
