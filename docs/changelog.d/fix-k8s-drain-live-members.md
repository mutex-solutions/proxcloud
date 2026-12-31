### Fixed

- The optional Kubernetes worker drain wait no longer confirms removal while either load balancer still has the worker in HAProxy or the kernel's UDP table after an interrupted reload. The wait still allows deletion on timeout. See [setup and limits](../managed-k8s.md#optional-worker-drain-wait) and #1508.
