### Changed

- The platform release moves to cluster chart 0.3.5, for new customer clusters and for the platform's own cluster. A platform from 0.16.0 to 0.19.1 can be upgraded, and no machine of the platform is replaced.
- A new installation can put the platform's three control plane machines on three Proxmox nodes (`controlPlane.nodes`). An installed platform cannot be moved to it, and the recovery time after the loss of a node is not measured.
- New customer clusters on Kubernetes 1.35 or later pull from the platform's container registry without a Secret, and new clusters can take bare metal workers. An existing cluster gets this with its own platform update, not with the upgrade of the platform. **With a container registry switched on, that update replaces every worker of the cluster once, also through Bump and Bump all**: agree on a time with the owners, and attach the cluster's namespaces to the registry after it.
