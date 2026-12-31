### Added

- **Allowed API CIDRs** of a managed Kubernetes cluster can be changed after it was made, on the cluster's page or with the action `SET_ALLOWED_CIDRS`. Before, the list was fixed at create. No worker is replaced and the API server does not restart. Include the address your nodes connect from: they use the same address as you do.
