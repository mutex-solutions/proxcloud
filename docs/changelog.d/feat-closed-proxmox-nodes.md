### Changed

- Proxmox placement now checks whether a node is open for new servers, volumes and image imports. No nodes are closed on upgrade, so users see no change.

### Upgrade notes

- No action is required. The API creates the empty host table at startup.
