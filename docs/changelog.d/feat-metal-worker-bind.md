### Added

- Operators can bind a delivered bare metal machine to a managed Kubernetes cluster (`POST .../worker-intents/{request_id}/bind`). Binding keeps storage drivers and address announcements on VM workers, limits what may run on the machine to pods with scratch storage, keeps it out of load balancers, and opens the worker ports between the machine and the VM workers only. It needs cluster chart 0.3.5 and the worker firewall. A planning hold no longer blocks the platform update to that chart. See [Bind the machine](../metal-worker.md#bind-the-machine).
