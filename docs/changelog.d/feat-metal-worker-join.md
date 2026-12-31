### Added

- Operators can join a bound bare metal machine to its managed Kubernetes cluster (`POST .../worker-intents/{request_id}/join`). The answer is a script to run on the machine within 30 minutes. The portal approves exactly one certificate request, the one of this machine, deletes the bootstrap token and shows the hold as `active` once the node is ready with the leased address. A join that gave no access can be repeated; after an approved request the machine must be detached first. See [Join the machine](../metal-worker.md#join-the-machine).
