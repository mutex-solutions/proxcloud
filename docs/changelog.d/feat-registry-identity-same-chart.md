### Fixed

- A Kubernetes cluster on the current platform version can now be set up for a container registry that was switched on later. Its page offers the platform update and says that every worker is replaced once. Before, the registry page asked for an update that the cluster page did not offer.
- After a second container registry is added, the registry page counts a worker as ready for it only once that worker was replaced and can pull from it.
