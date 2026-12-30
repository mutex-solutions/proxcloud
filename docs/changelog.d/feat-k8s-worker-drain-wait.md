### Added

- Operators can opt a Kubernetes cluster into a short wait before a departing worker's VM is removed. The wait ends when both load balancer appliances confirm the worker has left the pools, or after a timeout. It never vetoes deletion. See [setup and limits](../managed-k8s.md#optional-worker-drain-wait) and #1508.
