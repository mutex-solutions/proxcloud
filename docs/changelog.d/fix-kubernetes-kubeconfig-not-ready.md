### Fixed

- Downloading a Kubernetes cluster's kubeconfig while the control plane or its credentials are still being created now returns `409` with a message to try again. The API and the `get_kubeconfig` MCP tool previously reported an internal error.
