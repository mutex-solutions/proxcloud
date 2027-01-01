### Added

- Where a Proxmox provider offers HTTP routing, `UPDATE_CONFIG` of a load balancer takes host and path rules and cookie sessions. Such a change needs the configuration as last read in `expected`, so a concurrent edit is refused instead of lost. When the offer closes, existing rules and cookies keep working and can be removed.

### Fixed

- A load balancer configuration is no longer saved when its project is suspended or its deletion begins while the change is being checked.
