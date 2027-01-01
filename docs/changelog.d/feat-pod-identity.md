### Added

- Pods in a managed Kubernetes cluster can act as a [service account](../api.md#workload-identity) without a stored ProxCloud key. They exchange their own Kubernetes token for a project token that lasts one hour. Project managers choose the cluster, namespace and Kubernetes service account. The feature is off until the operator switches on **Workload identity** in System → Configuration.
