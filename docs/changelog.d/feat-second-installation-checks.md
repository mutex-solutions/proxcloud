### Added

- Saving [managed services](docs/managed-services.md#this-path-or-the-installer) now returns `409 location_conflict` and names the other location if the save would reuse a name, host or address range. Existing conflicts do not block upgrades.
- The installer checks the Proxmox endpoint before updating a provider and gives the sandbox mirror account only to its own provider. On older split sites, rerun stage 60 to record the platform subnet before adding another location through the portal API.
