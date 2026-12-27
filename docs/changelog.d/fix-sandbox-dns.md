### Fixed

- **Managed services** checks sandbox DNS before installation, for both shared and separate clusters. If isolation blocks every resolver, the check names the addresses and networks and tells you how to set `spec.sandbox.dns`. It only warns if some resolvers are blocked or the installed platform has already registered this sandbox deployment. On either cluster, the installer can now show the node and pull error while it waits for a Cilium agent image.
