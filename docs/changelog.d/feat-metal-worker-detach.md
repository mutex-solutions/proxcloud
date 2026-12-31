### Added

- Operators can detach a bare metal machine from a managed Kubernetes cluster without erasing it (`POST .../worker-intents/{request_id}/detach`). The portal drains the node, gives the operator a reset script for the machine, removes the firewall rules, blocks the cluster API for the machine and deletes the node. After that the cluster can be upgraded and the machine returned. `force` is for a machine that no longer answers: it skips the drain and the reset only. It also ends a binding whose machine never joined. See [Detach the machine](../metal-worker.md#detach-the-machine).

### Changed

- The return of a machine that is an active node of a cluster answers `409` until the machine is detached. A return closes the port, and the node could then not be drained.
