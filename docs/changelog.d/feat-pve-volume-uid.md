### Added

- **Proxmox volume identity (qualification only, off by default).** A verified volume can carry a `uid` across a change of server, storage or cache row. Look it up with `POST /api/v1/project/{id}/resource?type=VOLUME&uid={uuid}` and `x-service-id`. If a move is unresolved, keep the existing state; do not create another disk. [Rollout and limits](../pve-volume-identity.md).
