### Added

- Operators can [prepare the Proxmox install image and join approved servers](../install.md#add-a-portal-installed-proxmox-server) with `make server-media` and `make servers`. An optional timer resumes interrupted joins. The installer keeps HA in maintenance until the portal tests and opens the node, then includes it in the site inventory.
